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
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// requestLog keeps what a controller asks of the API server: the writes in
// one namespace but events, which are sent in the background, and the number
// of requests on a GPUPoolClass.
type requestLog struct {
	namespace string
	// gone tells whether the controller's copy shows the reservation gone. The
	// answer to the accepted removal of the finalizer is held until then: the
	// queue runs no other pass of the reservation meanwhile, and every later
	// one finds nothing and sends nothing. So with that answer the log is
	// complete. Without it, a pass from the old copy could still send one.
	gone func(context.Context) bool

	mu      sync.Mutex
	writes  []sentWrite // in the order sent
	classes int
}

// sentWrite is one write: verb and resource, the step of a reservation it
// stores (reservationStep), the version it starts from (compared, never told)
// and the answer (0: none yet, -1: none came).
type sentWrite struct {
	what, step, version string
	code                int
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
			w.step, w.version = reservationStep(w.what, body)
		}
		l.mu.Lock()
		i := len(l.writes) // its place is the order sent, not answered
		l.writes = append(l.writes, w)
		l.mu.Unlock()
		res, err := next.RoundTrip(req)
		code := -1
		if err == nil {
			code = res.StatusCode
		}
		if w.step == stepRemoved && code == http.StatusOK && !l.waitGone(req.Context()) {
			code = -1
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.writes[i].code = code
		return res, err
	})
}

// waitGone waits until gone, at most waitTimeout.
func (l *requestLog) waitGone(ctx context.Context) bool {
	for end := time.Now().Add(waitTimeout); !l.gone(ctx); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) || ctx.Err() != nil {
			return false
		}
	}
	return true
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
	stepAdded        = "finalizer added"
	stepRemoved      = "finalizer removed"
	// stepStart is stored by a controller that has just started and whose copy
	// of the cluster is behind (copyBehind): it places nothing yet.
	stepStart = "start"
	// stepLate is sent after a refused stepRemoved, from the same old version:
	// a needless write (docs/follow-ups.md), never an accepted one.
	stepLate = "pendingCloses only"
)

// reservationSteps are the accepted writes of one reservation from its
// creation to its release, in order. stepStart can come after the first.
var reservationSteps = []string{stepAdded, "Pending", "Reserved", "Releasing", "Released", stepRemoved}

// otherWrites are the other writes of one reservation.
var otherWrites = map[string]int{
	"POST resourceclaims":         1,
	"PATCH resourceclaims/status": 3, // reserved, the allocation pod's entry pruned, released
	"DELETE resourceclaims":       1,
	"POST pods":                   1,
	"DELETE pods":                 1,
}

// reservationStep tells which step a patch of a reservation stores, by what it
// sets, and the version it starts from. Any other patch is told by the names
// of its fields.
func reservationStep(what string, body []byte) (step, version string) {
	var patch struct{ Metadata, Status map[string]json.RawMessage }
	var set struct {
		Metadata metav1.ObjectMeta
		Status   struct {
			Phase      string
			Conditions []metav1.Condition
		}
	}
	if json.Unmarshal(body, &patch) != nil || json.Unmarshal(body, &set) != nil {
		return "unreadable", ""
	}
	version = set.Metadata.ResourceVersion
	fields := func(m map[string]json.RawMessage) string { return strings.Join(slices.Sorted(maps.Keys(m)), " ") }
	reason := func(kind string) string {
		if c := meta.FindStatusCondition(set.Status.Conditions, kind); c != nil {
			return c.Reason
		}
		return ""
	}
	if what == patchReservation {
		switch f := fields(patch.Metadata); {
		case f != "finalizers resourceVersion":
			return "other: " + f, version
		case slices.Equal(set.Metadata.Finalizers, []string{Finalizer}):
			return stepAdded, version
		case string(patch.Metadata["finalizers"]) == "null":
			return stepRemoved, version
		}
		return "other finalizers", version
	}
	f, phase, reserved := fields(patch.Status), set.Status.Phase, reason(v1alpha1.ConditionReserved)
	closed := string(patch.Status["pendingCloses"]) == "null"
	switch {
	case f == "claimName conditions expiresAt observedGeneration team" && reserved == "" &&
		reason(v1alpha1.ConditionTeamAccess) == v1alpha1.ReasonTeamMember:
		return stepStart, version
	case phase == "Pending" && reserved == v1alpha1.ReasonWaitingForAllocation,
		phase == "Reserved" && reserved == v1alpha1.ReasonReserved,
		phase == "Releasing" && reserved == v1alpha1.ReasonWaitingForClaimDeletion:
		return phase, version
	case f == "conditions pendingCloses" && closed && reserved == v1alpha1.ReasonWaitingForClaimDeletion &&
		reason(v1alpha1.ConditionReleased) == v1alpha1.ReasonWaitingForClaimDeletion:
		return "Released", version
	case f == "pendingCloses" && closed:
		return stepLate, version
	}
	return "other: " + f, version
}

// wrongWrites tells what is wrong with the writes of one reservation. What the
// API server accepts is exact. A pass that starts before the controller's copy
// shows its own last write sends one from the version that write replaced,
// gets a 409 and starts again: a race, of which only so many are allowed.
func wrongWrites(writes []sentWrite) (wrong []string) {
	var steps []string
	others, races := map[string]int{}, map[string]int{}
	replaced := map[string]bool{} // versions an accepted write started from
	race := func(i int) bool {
		w := writes[i]
		if w.code != http.StatusConflict || !replaced[w.version] || slices.Contains(steps, stepRemoved) {
			return false
		}
		if w.step == stepLate {
			before := writes[i-1] // there is one: the version is replaced
			return before.step == stepRemoved && before.code == http.StatusConflict && before.version == w.version
		}
		return w.step == stepStart || slices.Contains(reservationSteps, w.step)
	}
	for i, w := range writes {
		switch {
		case w.step != "" && w.version != "" && w.code == http.StatusOK:
			steps = append(steps, w.step)
			replaced[w.version] = true
		case w.step == "" && w.code/100 == 2:
			others[w.what]++
		case race(i):
			races[w.what]++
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
	if r, s := races[patchReservation], races[patchStatus]; r > 2 || s > 4 || r+s > 5 {
		wrong = append(wrong, fmt.Sprintf("races: %d of the reservation, %d of its status; want at most 2, 4 and 5 together", r, s))
	}
	return wrong
}

// call is one request of a test and its answer (-1: none comes).
type call struct {
	method, path, body string
	code               int
}

// send sends c through l.
func (l *requestLog) send(t *testing.T, c call) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), c.method, "http://x/apis/g/v1/namespaces/ns/"+c.path, strings.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	res, err := l.wrap(roundTripper(func(req *http.Request) (*http.Response, error) {
		if b, err := io.ReadAll(req.Body); err != nil || string(b) != c.body {
			t.Errorf("%s %s: sent %q (%v), want %q", c.method, c.path, b, err, c.body)
		}
		if c.code < 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: c.code, Body: http.NoBody}, nil
	})).RoundTrip(req)
	if (err != nil) != (c.code < 0) {
		t.Errorf("%s %s: %v", c.method, c.path, err)
	}
	if err == nil {
		_ = res.Body.Close()
	}
}

// TestWrongWrites: requests as the controller sends them, through the log and
// the check. A race is no fault; one accepted write more, less, out of its
// order or with other content is. Nothing told holds a value of a request.
func TestWrongWrites(t *testing.T) {
	root := func(code int, version, finalizers string) call {
		return call{"PATCH", "gpureservations/private", `{"metadata":{` + finalizers + `"resourceVersion":"private` + version + `"}}`, code}
	}
	status := func(code int, version, fields string, conditions ...string) call {
		for i, c := range conditions {
			kind, reason, _ := strings.Cut(c, "=")
			conditions[i] = `{"type":"` + kind + `","reason":"` + reason + `","message":"private"}`
		}
		if len(conditions) > 0 {
			fields += `,"conditions":[` + strings.Join(conditions, ",") + `]`
		}
		return call{"PATCH", "gpureservations/private/status", `{"metadata":{"resourceVersion":"private` + version + `"},"status":{` + fields + `}}`, code}
	}
	const add, remove = `"finalizers":["` + Finalizer + `"],`, `"finalizers":null,`
	const known = `"claimName":"private","expiresAt":"private","observedGeneration":1,"team":"private"`
	const trimmed, member, ending = `"pendingCloses":null`, "TeamAccess=TeamMember", "Reserved=WaitingForClaimDeletion"
	start := func(code int) call { return status(code, "2", known, member) }
	pending := func(code int, version string) call {
		return status(code, version, `"phase":"Pending"`, "Reserved=WaitingForAllocation", member)
	}
	claim := call{"PATCH", "resourceclaims/private/status", `{}`, 200}
	healthy := []call{
		0: root(200, "1", add), 1: {"POST", "resourceclaims", `{}`, 201}, 2: {"POST", "pods", `{}`, 201},
		3: pending(200, "3"), 4: claim, 5: {"DELETE", "pods/private", `{}`, 200}, 6: claim,
		7: status(200, "4", `"phase":"Reserved","device":"private"`, "Reserved=Reserved"),
		8: status(200, "5", `"phase":"Releasing","holdEndedAt":"private"`, ending),
		9: claim, 10: {"DELETE", "resourceclaims/private", `{}`, 200},
		11: status(200, "6", trimmed, ending, "Released=WaitingForClaimDeletion"),
		12: root(200, "7", remove),
		13: {"POST", "events", `{}`, 201}, 14: {"GET", "gpureservations/private", "", 200},
	}
	with := func(at int, more ...call) []call { return slices.Insert(slices.Clone(healthy), at, more...) }
	instead := func(at int, c call) []call { return slices.Replace(slices.Clone(healthy), at, at+1, c) }
	late := status(409, "6", trimmed)
	// As seen with slowed watches: a start and five races.
	seen := slices.Concat(healthy[:1], []call{start(200), start(409), start(409)}, healthy[1:4], []call{pending(409, "3")},
		healthy[4:12], []call{root(409, "6", remove), late}, healthy[12:])

	check := func(name string, calls []call, faults int) {
		t.Helper()
		log := &requestLog{namespace: "ns", gone: func(context.Context) bool { return true }}
		for _, c := range calls {
			log.send(t, c)
		}
		got := wrongWrites(log.answers(0))
		if len(got) != faults || strings.Contains(fmt.Sprint(got, log.writes), "private") {
			t.Errorf("%s: %d faults %q, want %d", name, len(got), got, faults)
		}
	}
	check("healthy", healthy, 0)
	check("a start and five races", seen, 0)
	check("both finalizer writes refused", slices.Concat(healthy[:4], []call{root(409, "1", add)}, healthy[4:12], []call{root(409, "6", remove), late}, healthy[12:]), 0)

	// Too many, or no race.
	check("six races", slices.Insert(slices.Clone(seen), 4, root(409, "1", add)), 1)
	check("three of the reservation", with(1, root(409, "1", add), root(409, "1", add), root(409, "1", add)), 1)
	check("five of its status", with(4, pending(409, "3"), pending(409, "3"), pending(409, "3"), pending(409, "3"), pending(409, "3")), 1)
	check("a conflict from the current version", with(4, pending(409, "4")), 1)
	check("an unrelated conflict", with(4, status(409, "3", `"consumers":["private"]`)), 1)
	check("an unreadable conflict", with(4, call{"PATCH", "gpureservations/private/status", `private`, 409}), 1)
	check("a late write alone", with(12, late), 1)
	check("a late write from another version", with(12, root(409, "6", remove), status(409, "5", trimmed)), 1)
	check("a late write after an accepted removal", with(13, status(409, "7", trimmed)), 1)
	check("a conflict of a pod", with(3, call{"POST", "pods", `{}`, 409}), 1)
	check("not a conflict", with(4, pending(422, "3")), 1)
	check("not found after the removal", with(13, root(404, "7", remove)), 1)
	check("a conflict after the removal", with(13, root(409, "7", remove)), 1)
	check("no answer", with(4, pending(-1, "3")), 1)

	// One accepted write more or less, or in another order.
	for i, c := range healthy[:13] {
		check(fmt.Sprintf("without write %d", i), slices.Delete(slices.Clone(healthy), i, i+1), 1)
		check(fmt.Sprintf("write %d twice", i), with(i, c), 1)
	}
	check("Releasing before Reserved", slices.Concat(healthy[:7], healthy[8:9], healthy[7:8], healthy[9:]), 1)
	check("a start twice", with(1, start(200), start(200)), 1)
	check("a late start", with(4, start(200)), 1)
	check("a late write accepted", with(12, status(200, "6", trimmed)), 1)
	check("the same instead of a start", with(1, status(200, "2", trimmed)), 1)
	check("an unknown write", with(1, call{"PUT", "gpureservations/private", `{}`, 200}), 1)

	// Another write in the place of a step.
	check("another finalizer", instead(0, root(200, "1", `"finalizers":["private"],`)), 1)
	check("one finalizer more", instead(0, root(200, "1", `"finalizers":["`+Finalizer+`","private"],`)), 1)
	check("no finalizers in the removal", instead(12, root(200, "7", "")), 1)
	check("another finalizer left", instead(12, root(200, "7", `"finalizers":["private"],`)), 1)
	check("a start without conditions", with(1, status(200, "2", known+`,"conditions":[]`)), 1)
	check("a start not admitted", with(1, status(200, "2", known, "TeamAccess=TeamDisabled")), 1)
	check("a start that is Reserved", with(1, status(200, "2", known, member, "Reserved=Reserved")), 1)
	check("Pending for another reason", instead(3, status(200, "3", `"phase":"Pending"`, "Reserved=Queued")), 1)
	check("Reserved for another reason", instead(7, status(200, "4", `"phase":"Reserved"`, "Reserved=ClaimInUse")), 1)
	check("Releasing for another reason", instead(8, status(200, "5", `"phase":"Releasing"`, "Reserved=Reserved")), 1)
	check("Released for another reason", instead(11, status(200, "6", trimmed, ending, "Released=ClaimInUse")), 1)
	check("Released without the condition", instead(11, status(200, "6", trimmed, ending)), 1)
	check("Released with the closes kept", instead(11, status(200, "6", `"pendingCloses":["private"]`, ending, "Released=WaitingForClaimDeletion")), 1)
	check("another code than 200", instead(3, pending(202, "3")), 2)
	check("no version", instead(3, call{"PATCH", healthy[3].path, strings.Replace(healthy[3].body, `"private3"`, `""`, 1), 200}), 2)
}

// TestRequestLogAnswers: a late answer is waited for, also the one held until
// the reservation is gone; without one the write stays open, which is a fault.
func TestRequestLogAnswers(t *testing.T) {
	const removal = `{"metadata":{"finalizers":null,"resourceVersion":"1"}}`
	for _, c := range []struct {
		name       string
		late, gone time.Duration
		want       string
	}{
		{"late", 2 * time.Second, 0, "[200 PATCH gpureservations finalizer removed]"},
		{"never", time.Hour, 0, "[0 PATCH gpureservations finalizer removed]"},
		{"gone late", 0, 2 * time.Second, "[200 PATCH gpureservations finalizer removed]"},
		{"never gone", 0, time.Hour, "[-1 PATCH gpureservations finalizer removed]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begun := time.Now()
				log := &requestLog{namespace: "ns", gone: func(context.Context) bool { return time.Since(begun) >= c.gone }}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://x/apis/g/v1/namespaces/ns/gpureservations/r", strings.NewReader(removal))
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					res, err := log.wrap(roundTripper(func(*http.Request) (*http.Response, error) {
						time.Sleep(c.late)
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					})).RoundTrip(req)
					if err == nil {
						_ = res.Body.Close()
					}
				}()
				synctest.Wait()
				writes := log.answers(2 * waitTimeout)
				if got := fmt.Sprint(writes); got != c.want {
					t.Errorf("%s, want %s", got, c.want)
				}
				if waited := time.Since(begun); waited < min(c.late+c.gone, waitTimeout) {
					t.Errorf("not waited for: %s", waited)
				}
				time.Sleep(c.late)
			})
		})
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
	log := &requestLog{namespace: ns, gone: func(ctx context.Context) bool {
		return apierrors.IsNotFound(testReconciler.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "one"}, &v1alpha1.GPUReservation{}))
	}}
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

	// Not reserve: it also drops the pod's entry from the claim, as the
	// resourceclaim controller does, at the same moment as the controller here,
	// whose own write is then refused (422) or not sent.
	ga := createAssignment(t, ns, "one", time.Hour)
	allocate(t, ga, waitForPod(t, ga))
	waitForAssignment(t, ga, "settled", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0 && g.Status.ObservedGeneration == g.Generation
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
