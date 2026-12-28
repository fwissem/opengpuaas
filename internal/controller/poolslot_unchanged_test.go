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

// requestLog counts what a controller asks of the API server: the writes in
// one namespace, by verb and resource, and every request on a GPUPoolClass.
type requestLog struct {
	namespace string

	mu      sync.Mutex
	writes  map[string]int
	classes int
	status  []string // the status writes of reservations, in order (statusWrite)
}

// roundTripper is a function as an http.RoundTripper.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// wrap counts every request sent through next.
func (l *requestLog) wrap(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		l.count(req)
		_, rest, _ := strings.Cut(req.URL.Path, "/namespaces/"+l.namespace+"/gpureservations/")
		if req.Method != http.MethodPatch || !strings.HasSuffix(rest, "/status") {
			return next.RoundTrip(req)
		}
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		i := len(l.status) // its place is the order sent, not answered
		l.status = append(l.status, statusWrite(body, nil))
		l.mu.Unlock()
		sent := req.Clone(req.Context())
		sent.Body = io.NopCloser(bytes.NewReader(body))
		res, err := next.RoundTrip(sent)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.status[i] = statusWrite(body, res)
		return res, err
	})
}

// statusWrite tells one status write of a reservation without its names: the
// answer, and what the patch sets of the phase, the reason of condition
// Reserved and the number of consumers ("-": it leaves it).
func statusWrite(body []byte, res *http.Response) string {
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
	code, reason, consumers := "no answer", "-", "-"
	if res != nil {
		code = strconv.Itoa(res.StatusCode)
	}
	if c := meta.FindStatusCondition(patch.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		reason = c.Reason
	}
	if raw := patch.Status.Consumers; raw != nil { // null: cleared
		var names []string
		_ = json.Unmarshal(raw, &names)
		consumers = strconv.Itoa(len(names))
	}
	return fmt.Sprintf("%s phase=%s reason=%s consumers=%s", code, cmp.Or(patch.Status.Phase, "-"), reason, consumers)
}

func (l *requestLog) count(req *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Contains(req.URL.Path, "/gpupoolclasses") {
		l.classes++
	}
	if _, rest, ok := strings.Cut(req.URL.Path, "/namespaces/"+l.namespace+"/"); ok && req.Method != http.MethodGet {
		// <resource>[/<name>[/<subresource>]]
		p := strings.Split(rest, "/")
		what := req.Method + " " + p[0]
		if len(p) > 2 {
			what += "/" + p[2]
		}
		l.writes[what]++
	}
}

// report returns the writes by verb and resource, and the number of requests
// on GPUPoolClasses.
func (l *requestLog) report() (map[string]int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.writes), l.classes
}

// writesOfOneReservation are the controller's writes for one reservation from
// its creation to its release, least and most, as counted on the code before
// the slot of the managed pools existed. Two of them vary with the moment the
// controller sees its own last write (25 runs on that code: 2 to 3 and 4 to
// 6). Events are left out: they are sent in the background.
var writesOfOneReservation = map[string][2]int{
	"POST resourceclaims":          {1, 1},
	"PATCH resourceclaims/status":  {3, 3},
	"DELETE resourceclaims":        {1, 1},
	"POST pods":                    {1, 1},
	"DELETE pods":                  {1, 1},
	"PATCH gpureservations":        {2, 3},
	"PATCH gpureservations/status": {4, 6},
}

// TestStatusWrite: a status write is told without a name of the cluster, and
// reaches the API server whole.
func TestStatusWrite(t *testing.T) {
	const body = `{"status":{"phase":"Reserved","claimName":"private","consumers":["private"],"conditions":[{"type":"Reserved","status":"True","reason":"Reserved","message":"private"}]}}`
	log := &requestLog{namespace: "ns", writes: map[string]int{}}
	sent := ""
	send := log.wrap(roundTripper(func(req *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(req.Body)
		sent = string(b)
		return &http.Response{StatusCode: http.StatusConflict, Body: http.NoBody}, err
	}))
	for _, b := range []string{body, `{"status":{"consumers":null}}`} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://x/apis/g/v1/namespaces/ns/gpureservations/r/status", strings.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		res, err := send.RoundTrip(req)
		if err != nil || sent != b {
			t.Fatalf("sent %q (%v), want %q", sent, err, b)
		}
		_ = res.Body.Close()
	}
	want := []string{"409 phase=Reserved reason=Reserved consumers=1", "409 phase=- reason=- consumers=0"}
	if !slices.Equal(log.status, want) || log.writes["PATCH gpureservations/status"] != 2 {
		t.Errorf("status writes %q, counted %v; want %q", log.status, log.writes, want)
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
	log := &requestLog{namespace: ns, writes: map[string]int{}}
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
	writes, classes := log.report()
	delete(writes, "POST events")
	delete(writes, "PATCH events")
	t.Logf("writes of one reservation: %v", writes)
	for what, n := range writes {
		if want := writesOfOneReservation[what]; n < want[0] || n > want[1] {
			t.Errorf("%s: %d times, want %d to %d", what, n, want[0], want[1])
		}
	}
	for what := range writesOfOneReservation {
		if writes[what] == 0 {
			t.Errorf("%s: never", what)
		}
	}
	if classes != 0 {
		t.Errorf("%d requests on GPUPoolClasses, want none", classes)
	}
	if t.Failed() {
		log.mu.Lock()
		defer log.mu.Unlock()
		t.Logf("status writes in order:\n%s", strings.Join(log.status, "\n"))
	}
}
