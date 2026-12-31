package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// sentWrite is one write: verb and resource, the step of a reservation it
// stores (reservationStep) and the answer (0: none yet, -1: none came).
type sentWrite struct {
	what, step string
	code       int
}

func (w sentWrite) String() string {
	return strings.TrimSpace(fmt.Sprintf("%d %s %s", w.code, w.what, w.step))
}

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
		if w.what == patchReservation || w.what == patchStatus {
			body, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = io.NopCloser(bytes.NewReader(body))
			w.step = reservationStep(w.what, body)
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

// answers returns the writes once each has its answer, or after wait: the
// answer to the last write can come after its effect was seen.
func (l *requestLog) answers(wait time.Duration) []sentWrite {
	for end := time.Now().Add(wait); ; time.Sleep(pollEvery) {
		l.mu.Lock()
		writes := slices.Clone(l.writes)
		l.mu.Unlock()
		open := slices.ContainsFunc(writes, func(w sentWrite) bool { return w.code == 0 })
		if !open || time.Now().After(end) {
			return writes
		}
	}
}

const (
	patchReservation = "PATCH gpureservations"
	patchStatus      = "PATCH gpureservations/status"
	// stepStart is stored by a controller that has just started and whose copy
	// of the cluster is behind (copyBehind): it places nothing yet.
	stepStart = "start"
)

// reservationSteps are the accepted writes of one reservation from its
// creation to its release, in order. stepStart can come after the first.
var reservationSteps = []string{"finalizer added", "Pending", "Reserved", "Releasing", "Released", "finalizer removed"}

// otherWrites are the other writes of one reservation.
var otherWrites = map[string]int{
	"POST resourceclaims":         1,
	"PATCH resourceclaims/status": 3, // reserved, the allocation pod's entry pruned, released
	"DELETE resourceclaims":       1,
	"POST pods":                   1,
	"DELETE pods":                 1,
}

// reservationStep tells which step a patch of a reservation stores, by the
// fields it sets. Any other patch is told by the names of its fields.
func reservationStep(what string, body []byte) string {
	var patch struct {
		Metadata struct{ Finalizers []string }
		Status   map[string]json.RawMessage
	}
	var set struct {
		Status struct {
			Phase      string
			Conditions []metav1.Condition
		}
	}
	if json.Unmarshal(body, &patch) != nil || json.Unmarshal(body, &set) != nil {
		return "unreadable"
	}
	if what == patchReservation {
		if len(patch.Metadata.Finalizers) > 0 {
			return "finalizer added"
		}
		return "finalizer removed"
	}
	fields := strings.Join(slices.Sorted(maps.Keys(patch.Status)), " ")
	reserved := ""
	if c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		reserved = c.Reason
	}
	switch phase := set.Status.Phase; {
	case fields == "claimName conditions expiresAt observedGeneration team" && reserved == "":
		return stepStart
	case phase == "Pending" && reserved == v1alpha1.ReasonWaitingForAllocation,
		phase == "Reserved" && reserved == v1alpha1.ReasonReserved,
		phase == "Releasing" && reserved == v1alpha1.ReasonWaitingForClaimDeletion:
		return phase
	case fields == "conditions pendingCloses" && string(patch.Status["pendingCloses"]) == "null" &&
		meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionReleased) != nil:
		return "Released"
	}
	return "other: " + fields
}

// wrongWrites tells what is wrong with the writes of one reservation. What the
// API server accepts is exact. A pass that starts before the controller's copy
// shows its own last write sends one from an old version, gets a 409 and
// starts again: the most of those are the most seen with slowed watches.
func wrongWrites(writes []sentWrite) (wrong []string) {
	var steps []string
	others, refused := map[string]int{}, map[string]int{}
	for _, w := range writes {
		switch accepted := w.code/100 == 2; {
		case accepted && w.step != "":
			steps = append(steps, w.step)
		case accepted:
			others[w.what]++
		case w.code == http.StatusConflict && w.step != "":
			refused[w.what]++
		default:
			wrong = append(wrong, "neither accepted nor a race: "+w.String())
		}
	}
	if len(steps) > 1 && steps[1] == stepStart {
		steps = slices.Delete(steps, 1, 2)
	}
	if !slices.Equal(steps, reservationSteps) {
		wrong = append(wrong, fmt.Sprintf("accepted steps %q, want %q", steps, reservationSteps))
	}
	if !maps.Equal(others, otherWrites) {
		wrong = append(wrong, fmt.Sprintf("other writes %v, want %v", others, otherWrites))
	}
	if r, s := refused[patchReservation], refused[patchStatus]; r > 2 || s > 4 || r+s > 5 {
		wrong = append(wrong, fmt.Sprintf("refused: %d of the reservation, %d of its status; want at most 2, 4 and 5 together", r, s))
	}
	return wrong
}

// TestRequestLog: a write is told without a name of the cluster, with its
// answer, and reaches the API server whole; reads and events are left out.
func TestRequestLog(t *testing.T) {
	log := &requestLog{namespace: "ns"}
	sent, code := "", 0
	send := log.wrap(roundTripper(func(req *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(req.Body)
		if sent = string(b); code < 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: code, Body: http.NoBody}, err
	}))
	const one = "gpureservations/private"
	status := func(fields string) string { return `{"metadata":{"resourceVersion":"1"},"status":{` + fields + `}}` }
	condition := func(kind, reason string) string {
		return `"conditions":[{"type":"` + kind + `","reason":"` + reason + `","message":"private"}]`
	}
	for _, r := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"PATCH", one, `{"metadata":{"finalizers":["private"]}}`, 200, "200 PATCH gpureservations finalizer added"},
		{"PATCH", one, `{"metadata":{"finalizers":null}}`, 409, "409 PATCH gpureservations finalizer removed"},
		{"PATCH", one + "/status", status(`"claimName":"private","expiresAt":"private","observedGeneration":1,"team":"private",` + condition("TeamAccess", "TeamMember")),
			200, "200 PATCH gpureservations/status start"},
		{"PATCH", one + "/status", status(`"phase":"Pending",` + condition("Reserved", "WaitingForAllocation")), 409, "409 PATCH gpureservations/status Pending"},
		{"PATCH", one + "/status", status(`"phase":"Reserved","device":"private",` + condition("Reserved", "Reserved")), 200, "200 PATCH gpureservations/status Reserved"},
		{"PATCH", one + "/status", status(`"phase":"Releasing",` + condition("Reserved", "WaitingForClaimDeletion")), 200, "200 PATCH gpureservations/status Releasing"},
		{"PATCH", one + "/status", status(`"pendingCloses":null,` + condition("Released", "WaitingForClaimDeletion")), 200, "200 PATCH gpureservations/status Released"},
		{"PATCH", one + "/status", status(`"pendingCloses":null`), 200, "200 PATCH gpureservations/status other: pendingCloses"},
		{"PATCH", one + "/status", status(`"consumers":["private"]`), 500, "500 PATCH gpureservations/status other: consumers"},
		{"PATCH", one + "/status", `private`, -1, "-1 PATCH gpureservations/status unreadable"},
		{"POST", "pods", `{}`, 201, "201 POST pods"},
		{"POST", "events", `{}`, 201, ""},
		{"GET", one, "", 200, ""},
		{"GET", "gpupoolclasses", "", 200, ""},
	} {
		req, err := http.NewRequestWithContext(t.Context(), r.method, "http://x/apis/g/v1/namespaces/ns/"+r.path, strings.NewReader(r.body))
		if err != nil {
			t.Fatal(err)
		}
		log.writes, code = nil, r.code
		res, err := send.RoundTrip(req)
		if err == nil {
			_ = res.Body.Close()
		}
		if (err != nil) != (r.code < 0) || sent != r.body {
			t.Errorf("%s %s: sent %q (%v), want %q", r.method, r.path, sent, err, r.body)
		}
		if got := strings.Trim(fmt.Sprint(log.writes), "[]"); got != r.want {
			t.Errorf("%s %s: logged %q, want %q", r.method, r.path, got, r.want)
		}
	}
	if log.classes != 1 {
		t.Errorf("%d requests on GPUPoolClasses, want 1", log.classes)
	}
}

// TestRequestLogAnswers: a late answer is waited for; without one the write
// stays open, which wrongWrites tells.
func TestRequestLogAnswers(t *testing.T) {
	for late, want := range map[time.Duration]string{time.Second: "[200 DELETE pods]", time.Hour: "[0 DELETE pods]"} {
		synctest.Test(t, func(t *testing.T) {
			log := &requestLog{namespace: "ns"}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, "http://x/api/v1/namespaces/ns/pods/p", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				res, err := log.wrap(roundTripper(func(*http.Request) (*http.Response, error) {
					time.Sleep(late)
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})).RoundTrip(req)
				if err == nil {
					_ = res.Body.Close()
				}
			}()
			synctest.Wait()
			if got := fmt.Sprint(log.answers(time.Minute)); got != want {
				t.Errorf("an answer after %s: %s, want %s", late, got, want)
			}
			time.Sleep(late)
		})
	}
}

// TestWrongWrites: a race is no fault; one accepted write more, less or out of
// its order is.
func TestWrongWrites(t *testing.T) {
	step := func(code int, step string) sentWrite {
		what := patchStatus
		if strings.HasPrefix(step, "finalizer") {
			what = patchReservation
		}
		return sentWrite{what, step, code}
	}
	var healthy []sentWrite
	for _, s := range reservationSteps {
		healthy = append(healthy, step(200, s))
	}
	for what, n := range otherWrites {
		healthy = append(healthy, slices.Repeat([]sentWrite{{what: what, code: 200}}, n)...)
	}
	start, last := step(200, stepStart), step(409, "other: pendingCloses")
	pending, removed := step(409, "Pending"), step(409, "finalizer removed")
	for _, c := range []struct {
		name  string
		at    int // where more is put
		more  []sentWrite
		wrong int
	}{
		{"healthy", 0, nil, 0},
		{"a start and two races, seven status writes", 1, []sentWrite{start, pending, removed, last}, 0},
		{"the most conflicts", 1, []sentWrite{start, pending, pending, pending, last, removed}, 0},
		{"three conflicts of the reservation", 1, []sentWrite{removed, removed, removed}, 1},
		{"five of its status", 1, []sentWrite{pending, pending, pending, pending, last}, 1},
		{"six together", 1, []sentWrite{pending, pending, pending, last, removed, removed}, 1},
		{"only pendingCloses, accepted", 1, []sentWrite{step(200, "other: pendingCloses")}, 1},
		{"the same after a start", 2, []sentWrite{start, step(200, "other: pendingCloses")}, 1},
		{"a step twice", 2, []sentWrite{step(200, "Pending")}, 1},
		{"a start twice", 1, []sentWrite{start, start}, 1},
		{"a late start", 2, []sentWrite{start}, 1},
		{"a claim write more", 0, []sentWrite{{what: "PATCH resourceclaims/status", code: 200}}, 1},
		{"an unknown write", 0, []sentWrite{{what: "PUT gpureservations", code: 200}}, 1},
		{"not a conflict", 1, []sentWrite{step(422, "Pending")}, 1},
		{"a conflict of another kind", 0, []sentWrite{{what: "POST pods", code: 409}}, 1},
		{"no answer came", 1, []sentWrite{step(-1, "Pending")}, 1},
		{"no answer yet", 1, []sentWrite{step(0, "Pending")}, 1},
	} {
		if got := wrongWrites(slices.Insert(slices.Clone(healthy), c.at, c.more...)); len(got) != c.wrong {
			t.Errorf("%s: %d faults %q, want %d", c.name, len(got), got, c.wrong)
		}
	}
	for i, w := range healthy {
		if len(wrongWrites(slices.Delete(slices.Clone(healthy), i, i+1))) != 1 {
			t.Errorf("without %s: not told", w)
		}
	}
	swapped := slices.Clone(healthy)
	swapped[2], swapped[3] = swapped[3], swapped[2]
	if len(wrongWrites(swapped)) != 1 {
		t.Error("Releasing before Reserved: not told")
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
	writes := log.answers(waitTimeout)
	for _, wrong := range wrongWrites(writes) {
		t.Error(wrong)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.classes != 0 {
		t.Errorf("%d requests on GPUPoolClasses, want none", log.classes)
	}
	t.Logf("%d writes of one reservation:", len(writes))
	for _, w := range writes {
		t.Log(w)
	}
}
