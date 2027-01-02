package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The keys of the administrator's Secret, mounted read-only.
const (
	keyURL         = "url"
	keyHMAC        = "hmac_key"
	keyBearerToken = "bearer_token"
	keyCA          = "ca.crt"
)

const (
	// maxFile bounds each key read from the Secret.
	maxFile = 64 << 10
	// minHMACKey is the shortest HMAC key accepted.
	minHMACKey = 32
	// The bounds of one try.
	dialTimeout      = 5 * time.Second
	handshakeTimeout = 5 * time.Second
	requestTimeout   = 10 * time.Second
	// maxResponse is the part of a response body read (and discarded).
	maxResponse = 4 << 10
	// maxResponseHeader bounds the response headers.
	maxResponseHeader = 16 << 10
)

var (
	// errNotConfigured: no url is mounted (the optional Secret is missing).
	errNotConfigured = errors.New("no url")
	// errLocalAddress: the address dialed is local or link-local.
	errLocalAddress = errors.New("refused local or link-local address")
)

// config is the Secret, read at each try so that a rotation needs no
// restart.
type config struct {
	url         *url.URL
	hmacKey     []byte
	bearerToken string
	roots       *x509.CertPool // nil: the system roots
}

// target is the url as logged: scheme and host only (the path and query
// often carry a secret).
func (c *config) target() string { return c.url.Scheme + "://" + c.url.Host }

// readConfig reads and checks the Secret mounted at dir. A key present but
// wrong refuses the whole configuration: never unsigned, never the system
// roots in place of a CA given.
func readConfig(dir string) (*config, error) {
	return parseConfig(func(key string) ([]byte, bool, error) { return readConfigKey(dir, key) })
}

func readConfigKey(dir, key string) ([]byte, bool, error) {
	f, err := os.Open(filepath.Join(dir, key)) //nolint:gosec // G304: dir is the administrator's --maintenance-webhook-dir, key one of four constants
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", key, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", key, err)
	}
	if len(b) > maxFile {
		return nil, false, fmt.Errorf("%s is larger than %d KiB", key, maxFile>>10)
	}
	return b, true, nil
}

// parseConfig also validates an immutable snapshot for a test notice.
func parseConfig(read func(string) ([]byte, bool, error)) (*config, error) {
	raw, ok, err := read(keyURL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotConfigured
	}
	u, err := checkURL(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	c := &config{url: u}
	if key, ok, err := read(keyHMAC); err != nil {
		return nil, err
	} else if ok {
		// Used as written: a trailing newline is part of the key.
		if len(key) < minHMACKey {
			return nil, fmt.Errorf("%s is shorter than %d bytes", keyHMAC, minHMACKey)
		}
		c.hmacKey = key
	}
	if tok, ok, err := read(keyBearerToken); err != nil {
		return nil, err
	} else if ok {
		c.bearerToken = strings.TrimSpace(string(tok))
	}
	if ca, ok, err := read(keyCA); err != nil {
		return nil, err
	} else if ok {
		c.roots = x509.NewCertPool()
		if !c.roots.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("%s holds no PEM certificate", keyCA)
		}
	}
	return c, nil
}

// checkURL parses the url: https with a host, no user information, no
// fragment. Its errors never quote it.
func checkURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	switch {
	case s == "" || err != nil:
		return nil, errors.New("url does not parse")
	case u.Scheme != "https":
		return nil, errors.New("url: want https")
	case u.Host == "" || u.Hostname() == "":
		return nil, errors.New("url has no host")
	case u.User != nil:
		return nil, errors.New("url: want no user information")
	case u.Fragment != "" || u.RawFragment != "" || strings.Contains(s, "#"):
		return nil, errors.New("url: want no fragment")
	}
	return u, nil
}

// metadata are the cloud metadata services outside link-local.
var metadata = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("168.63.129.16"),
}

var (
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour  = netip.MustParsePrefix("2002::/16")
	compatible = netip.MustParsePrefix("::/96")
)

// carried is the IPv4 address inside the IPv6 forms that a router or the
// kernel turns back into IPv4. Of the site's own NAT64 prefix only the /96
// layout is known.
func carried(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()
	switch {
	case nat64.Contains(a), nat64Local.Contains(a), compatible.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:16])), true
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}
	return netip.Addr{}, false
}

// refuseLocal refuses the addresses a webhook must never reach whatever DNS
// returns: loopback, link-local, cloud metadata, unspecified, this network
// (0.0.0.0/8), broadcast and multicast, also as the IPv4 address inside a
// NAT64, 6to4 or IPv4-compatible one. Private ranges stay
// allowed: an in-cluster or site receiver is the normal case. a is
// unmapped. Hostname verification, not this check, is what stops DNS
// rebinding.
func refuseLocal(a netip.Addr) error {
	thisNetwork := a.Is4() && a.As4()[0] == 0
	if a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsUnspecified() || a.IsMulticast() ||
		a.IsInterfaceLocalMulticast() || thisNetwork || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) ||
		slices.Contains(metadata, a) {
		return fmt.Errorf("%w %s", errLocalAddress, a)
	}
	if v4, ok := carried(a); ok {
		return refuseLocal(v4)
	}
	return nil
}

// checkDialed applies check to the address actually dialed, IPv4-mapped
// forms unmapped.
func checkDialed(check func(netip.Addr) error, address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: cannot parse the address dialed", errLocalAddress)
	}
	return check(ap.Addr().Unmap().WithZone(""))
}

// sender posts one try. Its two fields are test seams, unreachable from a
// flag or the Secret.
type sender struct {
	// checkAddr refuses a dialed address: refuseLocal.
	checkAddr func(netip.Addr) error
	// roundTripper builds the transport of a try; nil: newTransport.
	roundTripper func(*config) http.RoundTripper
}

func newSender() sender { return sender{checkAddr: refuseLocal} }

// newTransport is the transport of one try: TLS 1.2 or later against the
// CA given (else the system roots), the dial check, never a proxy (not
// even the environment's), no keep-alive (one per try, nothing left idle).
// It carries no cluster credential.
func (s sender) newTransport(c *config) *http.Transport {
	d := &net.Dialer{
		Timeout: dialTimeout,
		Control: func(_, address string, _ syscall.RawConn) error { return checkDialed(s.checkAddr, address) },
	}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: c.roots},
		TLSHandshakeTimeout:    handshakeTimeout,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxResponseHeader,
	}
}

// outcome is how a try ended.
type outcome int

const (
	outcomeSent    outcome = iota
	outcomeRetry           // 408, 429, 5xx, a network error
	outcomeFailed          // another 4xx, a 3xx (redirects are refused)
	outcomeRefused         // the dial check
)

// post makes one try; reason says why it did not send and names no part of
// the address, nor a key: it goes into the GPUPool's Warning event. The error
// of a try with no answer is returned for the log only (it may name the host
// and the address dialed, never the path or query).
func (s sender) post(ctx context.Context, c *config, id string, body []byte) (outcome, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url.String(), bytes.NewReader(body))
	if err != nil {
		return outcomeFailed, "cannot build the request", nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "opengpuaas-controller")
	req.Header.Set("X-OpenGPUaaS-Delivery", id)
	if c.hmacKey != nil {
		req.Header.Set("X-OpenGPUaaS-Signature", sign(c.hmacKey, time.Now(), body))
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	var tr http.RoundTripper
	if s.roundTripper != nil {
		tr = s.roundTripper(c)
	} else {
		t := s.newTransport(c)
		defer t.CloseIdleConnections()
		tr = t
	}
	client := &http.Client{
		Transport:     tr,
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error quotes the whole url: keep what is under it.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, errLocalAddress) {
			return outcomeRefused, "the target address is refused: it resolves to a local or link-local address", err
		}
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
			return outcomeRetry, "no answer (timed out)", err
		}
		return outcomeRetry, "no answer: the connection failed (the controller log says why)", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	code := resp.StatusCode
	reason := "the receiver answered HTTP " + strconv.Itoa(code)
	switch {
	case code >= 200 && code < 300:
		return outcomeSent, "", nil
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		return outcomeRetry, reason, nil
	case code >= 300 && code < 400:
		return outcomeFailed, reason + " (redirects are refused)", nil
	}
	return outcomeFailed, reason, nil
}

// sign is the X-OpenGPUaaS-Signature of body at t:
// t=<unix seconds>,v1=<hex HMAC-SHA256(key, t + "." + body)>. A receiver
// recomputes it and accepts a t within 5 minutes.
func sign(key []byte, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	h := hmac.New(sha256.New, key)
	h.Write([]byte(ts + "."))
	h.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(h.Sum(nil))
}
