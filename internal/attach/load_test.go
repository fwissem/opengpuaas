package attach

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"

	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// blockedReads is a cluster whose reads of the reservations of some
// namespaces last until released.
type blockedReads struct {
	mu      sync.Mutex
	asked   []string
	blocked []string
	reading chan struct{} // one for each read that waits
	release chan struct{}
}

func newBlockedReads(namespaces ...string) *blockedReads {
	return &blockedReads{blocked: namespaces, reading: make(chan struct{}, 100), release: make(chan struct{})}
}

func (b *blockedReads) list(ctx context.Context, namespace, _ string) ([]openshiftai.Reservation, error) {
	b.mu.Lock()
	b.asked = append(b.asked, namespace)
	b.mu.Unlock()
	if slices.Contains(b.blocked, namespace) {
		b.reading <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []openshiftai.Reservation{usable}, nil
}

func (b *blockedReads) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.asked)
}

func bodyOf(t *testing.T, namespace, object string) string {
	t.Helper()
	req := notebookRequest(object, "")
	req.Namespace = namespace
	body, err := json.Marshal(admissionv1.AdmissionReview{Request: req})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// countedBody counts what is read of a request.
type countedBody struct {
	io.Reader
	read *atomic.Int64
}

func (c countedBody) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// TestOneNamespaceLeavesRoom: the helper serves every team. The requests of
// one namespace take a part of the slots; however many and large the others
// are, they wait for their turn unread and without a slot, another namespace
// is served meanwhile, and they end by their deadline.
func TestOneNamespaceLeavesRoom(t *testing.T) {
	t.Parallel()
	b := newBlockedReads("a")
	h := newHarness()
	h.handler.reservations = b.list
	h.handler.timeout = time.Minute
	var wg sync.WaitGroup
	for range maxPerNamespace {
		wg.Go(func() { h.post(t, bodyOf(t, "a", notebook("gpur-x", false))) })
	}
	for range maxPerNamespace {
		<-b.reading
	}
	large := strings.Replace(notebook("gpur-x", false), `"spec":{`, `"spec":{"note":"`+strings.Repeat("x", 2<<20)+`",`, 1)
	if len(large) < 2<<20 {
		t.Fatal("the large object is not large")
	}
	const waiting = 3 * maxAtOnce
	var read atomic.Int64
	ctx, giveUp := context.WithCancel(t.Context())
	codes := make(chan int, waiting)
	for range waiting {
		body := bodyOf(t, "a", large)
		go func() {
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, Path, countedBody{strings.NewReader(body), &read}))
			codes <- rec.Code
		}()
	}
	for read.Load() < waiting*maxHead {
		runtime.Gosched()
	}
	for range 5 {
		if rec := h.post(t, bodyOf(t, "b", notebook("gpur-x", false))); rec.Code != http.StatusOK {
			t.Errorf("another namespace meanwhile: status %d %s", rec.Code, rec.Body)
		}
	}
	if n := len(h.handler.slots); n != maxPerNamespace {
		t.Errorf("%d slots taken by one namespace, want %d", n, maxPerNamespace)
	}
	if n := read.Load(); n != waiting*maxHead {
		t.Errorf("%d bytes read of the requests that wait, want the first %d of each", n, maxHead)
	}
	giveUp()
	for range waiting {
		if code := <-codes; code != http.StatusServiceUnavailable {
			t.Errorf("a request that waited too long: status %d, want 503", code)
		}
	}
	close(b.release)
	wg.Wait()
	if rec := h.post(t, bodyOf(t, "a", notebook("gpur-x", false))); rec.Code != http.StatusOK {
		t.Errorf("the namespace afterwards: status %d", rec.Code)
	}
	if n := len(h.handler.namespaces); n != 0 {
		t.Errorf("%d namespaces remembered with no request left", n)
	}
}

// TestBurstOfOneNamespace: a tool that applies fifty workbenches at once gets
// them all, one after the other.
func TestBurstOfOneNamespace(t *testing.T) {
	t.Parallel()
	h := newHarness()
	h.handler.reservations = func(context.Context, string, string) ([]openshiftai.Reservation, error) {
		time.Sleep(5 * time.Millisecond)
		return []openshiftai.Reservation{usable}, nil
	}
	h.handler.timeout = time.Minute // a loaded machine is no failure
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if rec := h.post(t, bodyOf(t, "a", notebook("gpur-x", false))); rec.Code != http.StatusOK {
				t.Errorf("status %d %s", rec.Code, rec.Body)
			}
		})
	}
	wg.Wait()
}

// TestNamespaceBeforeTheObject: the namespace that decides whose turn it is
// is read from the start of the request, and is the request's. A request that
// names it later gets no answer: a share of its own for such requests would
// give their author a second one.
func TestNamespaceBeforeTheObject(t *testing.T) {
	t.Parallel()
	body := bodyOf(t, "a", notebook("gpur-x", false))
	if got := namespaceOf([]byte(body)[:min(len(body), maxHead)]); got != "a" {
		t.Errorf("namespace %q, want a: does the API server's order still hold?", got)
	}
	longest := notebookRequest(notebook("gpur-x", false), "")
	longest.Name, longest.Namespace = strings.Repeat("n", 253), strings.Repeat("s", 63)
	text, err := json.Marshal(admissionv1.AdmissionReview{Request: longest})
	if err != nil {
		t.Fatal(err)
	}
	if got := namespaceOf(text[:min(len(text), maxHead)]); got != longest.Namespace {
		t.Errorf("the longest names: namespace %q", got)
	}
	for name, text := range map[string]string{
		"none": `{"request":{"uid":"u"}}`, "in the object": `{"request":{"object":{"namespace":"b"},"namespace":"a"}}`,
		"not in the request": `{"namespace":"b","request":{}}`, "no text": `{"request":{"namespace":7}}`, "cut": `{"request":{"namespace":"a`, "no object": `[]`, "empty": ``,
	} {
		if got := namespaceOf([]byte(text)); got != "" {
			t.Errorf("%s: namespace %q, want none", name, got)
		}
	}
	h := newHarness(usable)
	if rec := h.post(t, strings.Replace(body, `"namespace":"a"`, `"namespace":"b","namespace":"a"`, 1)); rec.Code != http.StatusBadRequest {
		t.Errorf("two namespaces: status %d, want 400", rec.Code)
	}
	// Hidden behind the object, or by a name that no object can have but that
	// its author chooses: no answer, before it takes anybody's place.
	late := strings.Replace(body, `"namespace":"a",`, "", 1)
	late = strings.TrimSuffix(strings.TrimSpace(late), "}}") + `,"namespace":"a"}}`
	named := notebookRequest(notebook("gpur-x", false), "")
	named.Name = strings.Repeat("n", 5000)
	text, err = json.Marshal(admissionv1.AdmissionReview{Request: named})
	if err != nil {
		t.Fatal(err)
	}
	h.handler.timeout = time.Second
	for range cap(h.handler.slots) {
		h.handler.slots <- struct{}{}
	}
	for what, hidden := range map[string]string{"after the object": late, "after a name of 5000 letters": string(text)} {
		if rec := h.post(t, hidden); rec.Code != http.StatusBadRequest {
			t.Errorf("the namespace %s: status %d, want 400 at once", what, rec.Code)
		}
	}
}

// TestRequestsEndInTime: the API server gives up after the webhook's timeout,
// and a server learns of it only once it has read the body: a request that
// waited too long for its turn ends by its own deadline, without a read for
// a caller that is gone.
func TestRequestsEndInTime(t *testing.T) {
	t.Parallel()
	namespaces := []string{"n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7"}
	b := newBlockedReads(namespaces...)
	h := newHarness()
	h.handler.reservations = b.list
	var wg sync.WaitGroup
	for i := range maxAtOnce {
		wg.Go(func() { h.post(t, bodyOf(t, namespaces[i%len(namespaces)], notebook("gpur-x", false))) })
	}
	for range maxAtOnce {
		<-b.reading
	}
	h.handler.timeout = 50 * time.Millisecond // of the requests from now on
	begin := time.Now()
	if rec := h.post(t, bodyOf(t, "late", notebook("gpur-x", false))); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a request without a slot: status %d, want 503", rec.Code)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("it waited %s", took)
	}
	close(b.release)
	wg.Wait()
	if n := b.count(); n != maxAtOnce {
		t.Errorf("%d reads, want %d: none for the request that had ended", n, maxAtOnce)
	}
	if answerTimeout >= 3*time.Second || ReadTimeout >= answerTimeout {
		t.Errorf("a read of %s in an answer of %s in the webhook's 3 s", ReadTimeout, answerTimeout)
	}
}

// TestMemoryOfHostileObjects: small JSON can decode to many times its size,
// and the API server sends an object to its webhooks before it validates it.
// An object of more values than any workload has gets no answer, before it is
// decoded; as many as may be decoded at once, each the worst that passes,
// stay far under the memory limit of helper.yaml.
func TestMemoryOfHostileObjects(t *testing.T) {
	object := func(values int, value string) string {
		return strings.Replace(notebook("gpur-x", false), `"spec":{`, `"spec":{"tolerations":[`+strings.TrimSuffix(strings.Repeat(value+",", values), ",")+`],`, 1)
	}
	h := newHarness(usable)
	if rec := h.post(t, bodyOf(t, "a", object(900_000, "{}"))); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("900000 empty objects: status %d, want 413", rec.Code)
	}
	// A comma in a text is no value.
	if rec := h.post(t, bodyOf(t, "a", object(1, `"`+strings.Repeat(`,{[\"`, maxValues)+`"`))); rec.Code != http.StatusOK {
		t.Errorf("a long text: status %d %s", rec.Code, rec.Body)
	}

	// {"a":{}} is two maps for three counted signs, the costliest JSON.
	body := bodyOf(t, "n", object(maxValues/3-50, `{"a":{}}`))
	namespaces := []string{"n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7"}
	b := newBlockedReads(namespaces...)
	h.handler.reservations = b.list
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	var wg sync.WaitGroup
	for i := range maxAtOnce {
		own := strings.Replace(body, `"namespace":"n"`, `"namespace":"`+namespaces[i%len(namespaces)]+`"`, 1)
		wg.Go(func() {
			if rec := h.post(t, own); rec.Code != http.StatusOK {
				t.Errorf("the most that passes: status %d %s", rec.Code, rec.Body)
			}
		})
	}
	for range maxAtOnce {
		select {
		case <-b.reading:
		case <-time.After(30 * time.Second):
			t.Fatal("not all are decoded")
		}
	}
	used := heap() - before
	close(b.release)
	wg.Wait()
	t.Logf("%d requests hold %d MiB", maxAtOnce, used>>20)
	if used > 128<<20 {
		t.Errorf("%d requests hold %d MiB, want under 128 of the 384 of the container", maxAtOnce, used>>20)
	}
}

// TestDecodeUsesTheRequestsNamespace: a profile that names the request's
// namespace is one of its own whatever namespace the object says.
func TestDecodeUsesTheRequestsNamespace(t *testing.T) {
	t.Parallel()
	h := newHarness(usable)
	object := strings.Replace(notebook("gpur-x", false), `"namespace":"a"`, `"namespace":"b"`, 1)
	object = strings.Replace(object, `"`+openshiftai.ProfileNameAnnotation+`"`, `"`+openshiftai.ProfileNamespaceAnnotation+`":"a","`+openshiftai.ProfileNameAnnotation+`"`, 1)
	if !strings.Contains(object, openshiftai.ProfileNamespaceAnnotation) || !strings.Contains(object, `"namespace":"b"`) {
		t.Fatal("the object is not the one meant")
	}
	if got := answer(t, h.review(t, notebookRequest(object, ""))); !got.Allowed || len(got.Patch) == 0 {
		t.Errorf("allowed %t, %v", got.Allowed, got.Result)
	}
}

// TestServeDrains: once told to stop, the webhook answers for a while: the
// cluster still sends it requests until every node knows that it goes.
func TestServeDrains(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeCertificate(t, dir, 1)
	ctx, cancel := context.WithCancel(t.Context())
	addrs, ended := make(chan []string, 1), make(chan error, 1)
	go func() {
		ended <- Serve(ctx, Options{
			WebhookAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0", ProbeAddr: "127.0.0.1:0", CertDir: dir,
			Webhook: say("webhook"), Metrics: say(""), Log: slog.New(slog.DiscardHandler), Drain: time.Second, listening: func(a []string) { addrs <- a },
		})
	}()
	addr := (<-addrs)[0]
	cancel()
	time.Sleep(100 * time.Millisecond)
	if status, body, _, err := get(t, insecure(), "https://"+addr+Path); err != nil || status != http.StatusOK || body != "webhook" {
		t.Errorf("just after the stop: %d %q, %v", status, body, err)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if _, _, _, err := get(t, insecure(), "https://"+addr+Path); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("after the end: %v, want no server", err)
	}
}
