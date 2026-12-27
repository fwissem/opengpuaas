package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	dto "github.com/prometheus/client_model/go"
)

const (
	// The secrets of the tests: none may appear in a log line or a failure
	// message.
	secretPath  = "pathsecret0123"
	secretQuery = "querysecret4567"
	secretToken = "bearersecret89ab"
)

// secretKey is a test HMAC key of 41 bytes, built at run time so that no
// key-like literal sits in the source.
var secretKey = "hmac" + strings.Repeat("k3y", 12) + "end"

// TestWebhookTransportHasNoProxy: the transport of a try uses no proxy,
// not even the environment's, and keeps no connection.
func TestWebhookTransportHasNoProxy(t *testing.T) {
	tr := newSender().newTransport(&config{})
	if tr.Proxy != nil || !tr.DisableKeepAlives || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("transport: proxy set %v, keep-alives off %v, TLS minimum %x", tr.Proxy != nil, tr.DisableKeepAlives, tr.TLSClientConfig.MinVersion)
	}
}

// TestNotifierIsLeaderOnly: only the leader sends.
func TestNotifierIsLeaderOnly(t *testing.T) {
	if !New(t.TempDir(), logr.Discard(), nil).NeedLeaderElection() {
		t.Error("the notifier runs on every replica")
	}
}

// TestWebhookTextWithoutTeam: reservations whose team is not recorded are
// counted without an empty team name.
func TestWebhookTextWithoutTeam(t *testing.T) {
	for n, want := range map[int32]string{
		1: "Card GPU-1234 of pool gpu-a.example.com (node worker-1) goes into maintenance on 2026-12-20T08:00:00Z; 1 reservation still runs then.",
		2: "Card GPU-1234 of pool gpu-a.example.com (node worker-1) goes into maintenance on 2026-12-20T08:00:00Z; 2 reservations still run then.",
	} {
		e := testEvent()
		e.Reservations, e.Teams = n, nil
		if got := e.text(); got != want {
			t.Errorf("%d without team:\n got %s\nwant %s", n, got, want)
		}
	}
}

func testEvent() Event {
	return Event{
		Kind:         EventScheduled,
		Pool:         "gpu-a.example.com",
		Card:         "GPU-1234",
		Node:         "worker-1",
		From:         time.Date(2026, time.December, 20, 8, 0, 0, 0, time.UTC),
		Reservations: 3,
		Teams:        []string{"alpha", "beta"},
	}
}

// counter is the value of the deliveries counter for an event and a result.
func counter(t *testing.T, kind, result string) float64 {
	t.Helper()
	var m dto.Metric
	if err := deliveries.WithLabelValues(kind, result).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func gaugeValue(t *testing.T, g interface{ Write(*dto.Metric) error }) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

// writeSecret writes the Secret's keys as the kubelet mounts them.
func writeSecret(t *testing.T, dir string, keys map[string]string) {
	t.Helper()
	for k, v := range keys {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// failures records the failure callback's calls.
type failures struct {
	mu      sync.Mutex
	reasons []string
}

func (f *failures) add(_ context.Context, e Event, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reasons = append(f.reasons, e.Kind+": "+reason)
}

func (f *failures) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reasons)
}

// syncBuffer is a log sink safe for the worker goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newTestNotifier returns a notifier on dir whose logs go to logs, with no
// wait between tries, allowing loopback targets (httptest listens on
// 127.0.0.1).
func newTestNotifier(dir string, logs io.Writer, f *failures) *Notifier {
	n := New(dir, logr.FromSlogHandler(slog.NewTextHandler(logs, nil)), f.add)
	n.waits = []time.Duration{0, 0, 0}
	n.checkAddr = func(a netip.Addr) error {
		if a.IsLoopback() {
			return nil
		}
		return refuseLocal(a)
	}
	return n
}

// receiver is an httptest TLS server that records the requests and answers
// with status (200 when 0).
type receiver struct {
	srv    *httptest.Server
	mu     sync.Mutex
	got    []*http.Request
	bodies [][]byte
	status int
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, req)
		r.bodies = append(r.bodies, b)
		status := r.status
		r.mu.Unlock()
		if status == http.StatusFound {
			http.Redirect(w, req, "/elsewhere", http.StatusFound)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) requests() ([]*http.Request, [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got), slices.Clone(r.bodies)
}

// secretDir is a mounted Secret naming r with every key set.
func (r *receiver) secretDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.srv.Certificate().Raw})
	writeSecret(t, dir, map[string]string{
		"url":          r.srv.URL + "/hook/" + secretPath + "?token=" + secretQuery + "\n",
		"hmac_key":     secretKey,
		"bearer_token": secretToken + "\n",
		"ca.crt":       string(ca),
	})
	return dir
}

// TestWebhookPayloadMinimal: the body is the documented JSON, with the
// delivery id inside it and nothing about namespaces, reservations by name
// or users; its worst case stays under 16 KiB.
func TestWebhookPayloadMinimal(t *testing.T) {
	e := testEvent()
	b, err := e.body()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":"v1","id":"` + e.ID() + `","event":"scheduled","pool":"gpu-a.example.com","card":"GPU-1234","node":"worker-1",` +
		`"from":"2026-12-20T08:00:00Z","reservations":3,"teams":["alpha","beta"],` +
		`"text":"Card GPU-1234 of pool gpu-a.example.com (node worker-1) goes into maintenance on 2026-12-20T08:00:00Z; 3 reservations of teams alpha, beta still run then."}`
	if string(b) != want {
		t.Errorf("body\n got %s\nwant %s", b, want)
	}
	var keys map[string]any
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatal(err)
	}
	for k := range keys {
		if !slices.Contains([]string{"version", "id", "event", "pool", "card", "node", "from", "reservations", "teams", "text"}, k) {
			t.Errorf("unexpected key %q", k)
		}
	}
	for _, bad := range []string{"namespace", "user", "requester", "group"} {
		if strings.Contains(strings.ToLower(string(b)), bad) {
			t.Errorf("body names %q: %s", bad, b)
		}
	}

	texts := map[string]Event{
		"Card GPU-1234 of pool gpu-a.example.com (node worker-1) has been in maintenance since 2026-12-20T08:00:00Z; 3 reservations of teams alpha, beta still run on it.": {Kind: EventStarted},
		"Card GPU-1234 of pool gpu-a.example.com (node worker-1) is no longer in maintenance from 2026-12-20T08:00:00Z: the entry was removed.":                            {Kind: EventCleared},
		"Card GPU-1234 of pool gpu-a.example.com goes into maintenance on 2026-12-20T08:00:00Z; no reservation runs on it then.":                                           {Kind: EventScheduled, Node: "-", Reservations: -1},
	}
	for want, patch := range texts {
		e := testEvent()
		e.Kind = patch.Kind
		if patch.Node == "-" {
			e.Node, e.Reservations, e.Teams = "", 0, nil
		}
		if got := e.text(); got != want {
			t.Errorf("text of %s:\n got %s\nwant %s", e.Kind, got, want)
		}
	}
	// No team: an empty list, never null.
	e.Teams = nil
	if b, _ := e.body(); !strings.Contains(string(b), `"teams":[]`) {
		t.Errorf("no team: %s", b)
	}

	// The worst case the CRDs allow: 253-character pool and node, 64 of card,
	// 16 teams of 63.
	worst := Event{Kind: EventScheduled, Pool: strings.Repeat("p", 253), Card: strings.Repeat("c", 64), Node: strings.Repeat("n", 253),
		From: e.From, Reservations: 1 << 30}
	for i := range 16 {
		worst.Teams = append(worst.Teams, strings.Repeat(strconv.Itoa(i%10), 63))
	}
	if b, _ := worst.body(); len(b) > maxBody {
		t.Errorf("worst body is %d bytes, over %d", len(b), maxBody)
	}
}

// TestWebhookDeliveryID: the id is the same for the same change and differs
// for another event, date or card.
func TestWebhookDeliveryID(t *testing.T) {
	a := testEvent()
	b := testEvent()
	b.Teams, b.Reservations = nil, 0 // not part of the change's identity
	if a.ID() != b.ID() {
		t.Error("same change, different ids")
	}
	for _, change := range []func(*Event){
		func(e *Event) { e.Kind = EventStarted },
		func(e *Event) { e.From = e.From.Add(time.Minute) },
		func(e *Event) { e.Card = "GPU-5678" },
		func(e *Event) { e.Pool = "gpu-b.example.com" },
	} {
		c := testEvent()
		change(&c)
		if c.ID() == a.ID() {
			t.Errorf("%+v has the id of %+v", c, a)
		}
	}
	if len(a.ID()) != 64 {
		t.Errorf("id %q: want 64 hex digits", a.ID())
	}
}

// TestWebhookDialRefusesLocal: the dial check refuses loopback, link-local,
// unspecified, this-network, broadcast and multicast addresses, IPv4-mapped
// forms included, and allows private and public ones.
func TestWebhookDialRefusesLocal(t *testing.T) {
	for _, a := range []string{"127.0.0.1:443", "127.9.9.9:443", "[::1]:443", "[::ffff:127.0.0.1]:443", "0.0.0.0:443", "0.0.0.1:443",
		"[::]:443", "169.254.169.254:443", "[::ffff:169.254.169.254]:443", "[fe80::1]:443", "224.0.0.1:443", "[ff02::1]:443",
		"255.255.255.255:443", "[::ffff:0.0.0.1]:443", "[::ffff:255.255.255.255]:443", "not-an-address",
		// The same addresses inside the other IPv6 forms that carry an IPv4
		// one: NAT64, 6to4 and IPv4-compatible.
		"[64:ff9b::a9fe:a9fe]:443", "[64:ff9b::7f00:1]:443", "[64:ff9b:1::a9fe:a9fe]:443", "[2002:a9fe:a9fe::1]:443",
		"[2002:7f00:1::]:443", "[::a9fe:a9fe]:443", "[::7f00:1]:443",
		// Cloud metadata outside link-local.
		"[fd00:ec2::254]:443", "100.100.100.200:443", "168.63.129.16:443", "[::ffff:100.100.100.200]:443",
		"[64:ff9b::6464:64c8]:443"} {
		if err := checkDialed(refuseLocal, a); !errors.Is(err, errLocalAddress) {
			t.Errorf("%s: got %v, want refused", a, err)
		}
	}
	for _, a := range []string{"10.1.2.3:443", "172.16.0.1:443", "192.168.1.1:443", "100.64.0.1:443", "8.8.8.8:443",
		"[2001:db8::1]:443", "[fd00::1]:443", "[::ffff:10.0.0.1]:443",
		"[64:ff9b::a01:203]:443", "[2002:a01:203::1]:443", "[fd00:ec2::1]:443", "100.100.100.201:443"} {
		if err := checkDialed(refuseLocal, a); err != nil {
			t.Errorf("%s: refused: %v", a, err)
		}
	}
}

// TestWebhookEndToEndTLS: a change reaches an https receiver as one signed
// POST with the id in the signed body and in the header, the bearer token,
// and nothing else.
func TestWebhookEndToEndTLS(t *testing.T) {
	r := newReceiver(t)
	var f failures
	var logs syncBuffer
	n := newTestNotifier(r.secretDir(t), &logs, &f)
	before := counter(t, EventScheduled, ResultSent)
	e := testEvent()
	if got := n.deliver(t.Context(), e); got != ResultSent {
		t.Fatalf("deliver = %s, want sent; logs:\n%s", got, logs.String())
	}
	if d := counter(t, EventScheduled, ResultSent) - before; d != 1 {
		t.Errorf("sent counter moved by %v, want 1", d)
	}
	reqs, bodies := r.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	req, body := reqs[0], bodies[0]
	want, _ := e.body()
	if !bytes.Equal(body, want) {
		t.Errorf("body\n got %s\nwant %s", body, want)
	}
	if req.Method != http.MethodPost || req.URL.Path != "/hook/"+secretPath || req.URL.Query().Get("token") != secretQuery {
		t.Errorf("request %s %s", req.Method, req.URL)
	}
	for h, v := range map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + secretToken, "X-Opengpuaas-Delivery": e.ID()} {
		if got := req.Header.Get(h); got != v {
			t.Errorf("header %s = %q, want %q", h, got, v)
		}
	}
	if !strings.Contains(string(body), `"id":"`+e.ID()+`"`) {
		t.Errorf("the id is not in the signed body: %s", body)
	}
	// The signature: t=<unix>,v1=<hex HMAC-SHA256(key, t + "." + body)>.
	sig := req.Header.Get("X-Opengpuaas-Signature")
	ts, mac, ok := strings.Cut(strings.TrimPrefix(sig, "t="), ",v1=")
	if !ok || !strings.HasPrefix(sig, "t=") {
		t.Fatalf("signature %q", sig)
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(sec, 0)).Abs() > time.Minute {
		t.Errorf("signature time %q", ts)
	}
	h := hmac.New(sha256.New, []byte(secretKey))
	h.Write([]byte(ts + "."))
	h.Write(body)
	if mac != hex.EncodeToString(h.Sum(nil)) {
		t.Errorf("signature %q does not verify", sig)
	}
	if got := f.list(); len(got) != 0 {
		t.Errorf("failures %v", got)
	}
}

// TestWebhookSignature: sign is HMAC-SHA256 over the time, a dot and the body.
func TestWebhookSignature(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	got := sign([]byte("k"), at, []byte(`{"id":"x"}`))
	h := hmac.New(sha256.New, []byte("k"))
	h.Write([]byte(`1800000000.{"id":"x"}`))
	if want := "t=1800000000,v1=" + hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("sign = %q, want %q", got, want)
	}
}

// TestWebhookUnsignedWithoutKey: no hmac_key, no signature header; no
// bearer_token, no Authorization.
func TestWebhookUnsignedWithoutKey(t *testing.T) {
	r := newReceiver(t)
	dir := r.secretDir(t)
	for _, k := range []string{"hmac_key", "bearer_token"} {
		if err := os.Remove(filepath.Join(dir, k)); err != nil {
			t.Fatal(err)
		}
	}
	var f failures
	if got := newTestNotifier(dir, io.Discard, &f).deliver(t.Context(), testEvent()); got != ResultSent {
		t.Fatalf("deliver = %s", got)
	}
	reqs, _ := r.requests()
	if len(reqs) != 1 || reqs[0].Header.Get("X-Opengpuaas-Signature") != "" || reqs[0].Header.Get("Authorization") != "" {
		t.Errorf("requests %v", reqs)
	}
}

// TestWebhookDialRefusesLinkLocalAndLoopback: with the shipped check, a
// receiver on 127.0.0.1 is never reached; the refusal is counted, not
// retried, and reported once.
func TestWebhookDialRefusesLinkLocalAndLoopback(t *testing.T) {
	r := newReceiver(t)
	var f failures
	n := newTestNotifier(r.secretDir(t), io.Discard, &f)
	n.checkAddr = refuseLocal
	before := counter(t, EventScheduled, ResultRefused)
	if got := n.deliver(t.Context(), testEvent()); got != ResultRefused {
		t.Fatalf("deliver = %s, want refused", got)
	}
	if reqs, _ := r.requests(); len(reqs) != 0 {
		t.Errorf("the loopback receiver got %d requests", len(reqs))
	}
	if d := counter(t, EventScheduled, ResultRefused) - before; d != 1 {
		t.Errorf("refused counter moved by %v", d)
	}
	if got := f.list(); len(got) != 1 || !strings.Contains(got[0], "refused") {
		t.Errorf("failures %v", got)
	}
}

// TestWebhookRefusesRedirect: a 3xx is a failure without a retry, and the
// redirect is never followed.
func TestWebhookRefusesRedirect(t *testing.T) {
	r := newReceiver(t)
	r.status = http.StatusFound
	var f failures
	before := counter(t, EventScheduled, ResultFailed)
	if got := newTestNotifier(r.secretDir(t), io.Discard, &f).deliver(t.Context(), testEvent()); got != ResultFailed {
		t.Fatalf("deliver = %s, want failed", got)
	}
	if reqs, _ := r.requests(); len(reqs) != 1 {
		t.Errorf("%d requests, want 1 (no retry, no redirect followed)", len(reqs))
	}
	if d := counter(t, EventScheduled, ResultFailed) - before; d != 1 {
		t.Errorf("failed counter moved by %v", d)
	}
	if got := f.list(); len(got) != 1 || !strings.Contains(got[0], "302") {
		t.Errorf("failures %v", got)
	}
}

// TestWebhookHTTPSOnly: the url must be https with a host, no user
// information and no fragment; anything else is refused before any dial.
func TestWebhookHTTPSOnly(t *testing.T) {
	r := newReceiver(t)
	https := r.srv.URL
	for _, u := range []string{"http" + strings.TrimPrefix(https, "https") + "/hook", "https://user:pw@" + strings.TrimPrefix(https, "https://"),
		https + "/hook#frag", "https:///nohost", "ftp://example.com/x", ""} {
		dir := r.secretDir(t)
		writeSecret(t, dir, map[string]string{"url": u})
		var f failures
		if got := newTestNotifier(dir, io.Discard, &f).deliver(t.Context(), testEvent()); got != ResultRefused {
			t.Errorf("url %q: deliver = %s, want refused", u, got)
		}
	}
	if reqs, _ := r.requests(); len(reqs) != 0 {
		t.Errorf("%d requests reached the receiver", len(reqs))
	}
}

// TestWebhookSecretFiles: a short hmac_key, a ca.crt without a certificate
// or an oversized key sends nothing (never unsigned, never system roots);
// surrounding whitespace of url and bearer_token is trimmed.
func TestWebhookSecretFiles(t *testing.T) {
	r := newReceiver(t)
	for name, keys := range map[string]map[string]string{
		"short hmac_key":    {"hmac_key": strings.Repeat("k", 31)},
		"ca without a cert": {"ca.crt": "not a certificate"},
		"oversized token":   {"bearer_token": strings.Repeat("t", maxFile+1)},
		"oversized url":     {"url": r.srv.URL + "/" + strings.Repeat("u", maxFile)},
	} {
		dir := r.secretDir(t)
		writeSecret(t, dir, keys)
		var f failures
		n := newTestNotifier(dir, io.Discard, &f)
		if got := n.deliver(t.Context(), testEvent()); got != ResultRefused {
			t.Errorf("%s: deliver = %s, want refused", name, got)
		}
		if n.refresh(t.Context()); gaugeValue(t, configured) != 0 {
			t.Errorf("%s: configured gauge is 1", name)
		}
	}
	if reqs, _ := r.requests(); len(reqs) != 0 {
		t.Errorf("%d requests reached the receiver", len(reqs))
	}
	// Exactly 32 bytes and surrounding whitespace: sent.
	dir := r.secretDir(t)
	writeSecret(t, dir, map[string]string{"hmac_key": strings.Repeat("k", 32), "url": "  " + r.srv.URL + "/x \r\n", "bearer_token": "\t" + secretToken + " \n"})
	var f failures
	if got := newTestNotifier(dir, io.Discard, &f).deliver(t.Context(), testEvent()); got != ResultSent {
		t.Fatalf("deliver = %s, want sent (%v)", got, f.list())
	}
	reqs, _ := r.requests()
	if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer "+secretToken {
		t.Errorf("requests %v", reqs)
	}
}

// TestWebhookMissingSecretOff: an empty mount (the optional Secret is
// missing) sends nothing, reports no failure, sets configured to 0, and is
// picked up once the url appears.
func TestWebhookMissingSecretOff(t *testing.T) {
	dir := t.TempDir()
	var f failures
	var logs syncBuffer
	n := newTestNotifier(dir, &logs, &f)
	sent := counter(t, EventScheduled, ResultSent)
	refused := counter(t, EventScheduled, ResultRefused)
	n.refresh(t.Context())
	if gaugeValue(t, configured) != 0 {
		t.Error("configured is 1 without a Secret")
	}
	if got := n.deliver(t.Context(), testEvent()); got != ResultNotConfigured {
		t.Errorf("deliver = %s, want not configured", got)
	}
	if counter(t, EventScheduled, ResultSent) != sent || counter(t, EventScheduled, ResultRefused) != refused || len(f.list()) != 0 {
		t.Error("a missing Secret counted a delivery or reported a failure")
	}
	n.refresh(t.Context())
	if c := strings.Count(logs.String(), "not configured"); c != 1 {
		t.Errorf("logged %d times, want once:\n%s", c, logs.String())
	}
	r := newReceiver(t)
	writeSecret(t, dir, map[string]string{"url": r.srv.URL + "/x"})
	writeSecret(t, dir, map[string]string{"ca.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.srv.Certificate().Raw}))})
	n.refresh(t.Context())
	if gaugeValue(t, configured) != 1 {
		t.Error("configured stays 0 once the url is there")
	}
}

// TestWebhookTimeoutAndRetryBounded: 408, 429, 5xx and network errors are
// tried 4 times, 10 s, 30 s and 90 s apart, each try bounded by 10 s; any
// other 4xx once; then one failure report.
func TestWebhookTimeoutAndRetryBounded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int // 0: the receiver never answers
		tries  []time.Duration
	}{
		{"503", http.StatusServiceUnavailable, []time.Duration{0, 10 * time.Second, 40 * time.Second, 130 * time.Second}},
		{"429", http.StatusTooManyRequests, []time.Duration{0, 10 * time.Second, 40 * time.Second, 130 * time.Second}},
		{"408", http.StatusRequestTimeout, []time.Duration{0, 10 * time.Second, 40 * time.Second, 130 * time.Second}},
		{"hangs", 0, []time.Duration{0, 20 * time.Second, 60 * time.Second, 160 * time.Second}},
		{"404", http.StatusNotFound, []time.Duration{0}},
		{"400", http.StatusBadRequest, []time.Duration{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeSecret(t, dir, map[string]string{"url": "https://hooks.example.com/x"})
				var f failures
				n := New(dir, logr.Discard(), f.add)
				start := time.Now()
				var tries []time.Duration
				n.roundTripper = func(*config) http.RoundTripper {
					return roundTripFunc(func(req *http.Request) (*http.Response, error) {
						tries = append(tries, time.Since(start))
						if tc.status == 0 {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
					})
				}
				if got := n.deliver(t.Context(), testEvent()); got != ResultFailed {
					t.Errorf("deliver = %s, want failed", got)
				}
				if !slices.Equal(tries, tc.tries) {
					t.Errorf("tries at %v, want %v", tries, tc.tries)
				}
				if got := f.list(); len(got) != 1 {
					t.Errorf("failures %v, want one", got)
				}
			})
		})
	}
	// A stop between tries ends the delivery at once, without a report.
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		writeSecret(t, dir, map[string]string{"url": "https://hooks.example.com/x"})
		var f failures
		n := New(dir, logr.Discard(), f.add)
		ctx, cancel := context.WithCancel(t.Context())
		n.roundTripper = func(*config) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				cancel()
				return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			})
		}
		start := time.Now()
		n.deliver(ctx, testEvent())
		if d := time.Since(start); d != 0 || len(f.list()) != 0 {
			t.Errorf("stopped after %v with failures %v", d, f.list())
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestWebhookQueueFullDrops: Enqueue never waits, even with the worker held
// by a receiver that never answers and the queue full: the new item is
// dropped and counted, and the queue length is on /metrics.
func TestWebhookQueueFullDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		writeSecret(t, dir, map[string]string{"url": "https://hooks.example.com/x"})
		var f failures
		n := New(dir, logr.Discard(), f.add)
		n.roundTripper = func(*config) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- n.Start(ctx) }()
		dropped := counter(t, EventStarted, ResultDropped)
		n.Enqueue(testEvent()) // the worker takes it and hangs
		synctest.Wait()
		start := time.Now()
		e := testEvent()
		e.Kind = EventStarted
		for range queueSize + 10 {
			n.Enqueue(e)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("Enqueue waited %v", d)
		}
		if got := counter(t, EventStarted, ResultDropped) - dropped; got != 10 {
			t.Errorf("dropped %v, want 10", got)
		}
		if got := gaugeValue(t, queueLength); got != queueSize {
			t.Errorf("queue length %v, want %d", got, queueSize)
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// TestWebhookNeverLogsURLPath: no log line and no failure report carries the
// url's path or query, the bearer token or the HMAC key, whatever happens.
func TestWebhookNeverLogsURLPath(t *testing.T) {
	r := newReceiver(t)
	var logs syncBuffer
	var f failures
	for _, status := range []int{0, http.StatusInternalServerError, http.StatusNotFound, http.StatusFound} {
		r.mu.Lock()
		r.status = status
		r.mu.Unlock()
		newTestNotifier(r.secretDir(t), &logs, &f).deliver(t.Context(), testEvent())
	}
	// Refused at dial, refused by the configuration, unreachable.
	n := newTestNotifier(r.secretDir(t), &logs, &f)
	n.checkAddr = refuseLocal
	n.deliver(t.Context(), testEvent())
	dir := r.secretDir(t)
	writeSecret(t, dir, map[string]string{"hmac_key": "short"})
	newTestNotifier(dir, &logs, &f).deliver(t.Context(), testEvent())
	dir = r.secretDir(t)
	writeSecret(t, dir, map[string]string{"url": "http://127.0.0.1:1/hook/" + secretPath + "?token=" + secretQuery})
	newTestNotifier(dir, &logs, &f).deliver(t.Context(), testEvent())
	dir = r.secretDir(t)
	writeSecret(t, dir, map[string]string{"url": "https://127.0.0.1:1/hook/" + secretPath + "?token=" + secretQuery})
	newTestNotifier(dir, &logs, &f).deliver(t.Context(), testEvent())

	text := logs.String() + strings.Join(f.list(), "\n")
	if !strings.Contains(logs.String(), "127.0.0.1") {
		t.Errorf("the logs do not name the host:\n%s", logs.String())
	}
	for _, s := range []string{secretPath, secretQuery, secretToken, secretKey, "/hook"} {
		if strings.Contains(text, s) {
			t.Errorf("%q leaked:\n%s", s, text)
		}
	}
	// The failure reports become the GPUPool's Warning event, which the
	// admin guide says carries no address at all (L1): no scheme, host or
	// port, for an answer, a refused dial or no answer.
	reports := f.list()
	for _, kind := range []string{"HTTP 500", "HTTP 404", "HTTP 302", "address is refused", "configuration is refused", "no answer"} {
		if !slices.ContainsFunc(reports, func(r string) bool { return strings.Contains(r, kind) }) {
			t.Errorf("no failure report says %q: %v", kind, reports)
		}
	}
	port := r.srv.URL[strings.LastIndexByte(r.srv.URL, ':'):]
	for _, rep := range reports {
		for _, s := range []string{"127.0.0.1", "https://", "http://", port, ":1 ", ":1:"} {
			if strings.Contains(rep, s) {
				t.Errorf("the failure report names the address (%q): %s", s, rep)
			}
		}
	}
}
