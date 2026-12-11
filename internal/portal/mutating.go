package portal

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// MaxWriteBodyBytes bounds the body of a state-changing request.
const MaxWriteBodyBytes = 1 << 20

// maxFieldBytes bounds each value of a form or a query the portal reads; the
// longest field its pages send is 317 bytes (F1).
const maxFieldBytes = 1024

// fieldTooLong reports whether a name or a value of v is longer than
// maxFieldBytes.
func fieldTooLong(v url.Values) bool {
	for k, vs := range v {
		if len(k) > maxFieldBytes {
			return true
		}
		for _, x := range vs {
			if len(x) > maxFieldBytes {
				return true
			}
		}
	}
	return false
}

// refuseFieldTooLong answers 400 to a request with a field longer than
// maxFieldBytes.
func (s *Server) refuseFieldTooLong(w http.ResponseWriter, r *http.Request) {
	s.log.Info("request refused: a field is too long", "path", r.URL.Path, "limit", maxFieldBytes)
	s.refuse(w, r, refusal{code: http.StatusBadRequest, plain: "a field is too long", title: "Not possible here",
		text: "A field of this request is longer than any the portal's pages send. Go back and use the page's own form."})
}

// FreshChecker is all a state-changing handler may use to check rights: the
// checks that read no cache. The cached methods are deliberately absent, so
// a write cannot rest on an answer given before a right was revoked.
type FreshChecker interface {
	CanFresh(ctx context.Context, id auth.Identity, verb, group, resource, namespace, name string) (bool, error)
	CanCreatePodsFresh(ctx context.Context, id auth.Identity, namespace string) (bool, error)
	IsAdminFresh(ctx context.Context, id auth.Identity) (bool, error)
	UserNamespacesFresh(ctx context.Context, id auth.Identity) ([]Namespace, error)
}

// freshView exposes only the fresh methods of the checker and the namespace
// finder.
type freshView struct {
	checker    *auth.Checker
	namespaces *Namespaces
}

func (v freshView) CanFresh(ctx context.Context, id auth.Identity, verb, group, resource, namespace, name string) (bool, error) {
	return v.checker.CanFresh(ctx, id, verb, group, resource, namespace, name)
}

func (v freshView) CanCreatePodsFresh(ctx context.Context, id auth.Identity, namespace string) (bool, error) {
	return v.checker.CanCreatePodsFresh(ctx, id, namespace)
}

func (v freshView) IsAdminFresh(ctx context.Context, id auth.Identity) (bool, error) {
	return v.checker.IsAdminFresh(ctx, id)
}

func (v freshView) UserNamespacesFresh(ctx context.Context, id auth.Identity) ([]Namespace, error) {
	return v.namespaces.UserNamespacesFresh(ctx, id)
}

// MutatingFunc handles a state-changing request on behalf of id, checking
// rights only through fresh.
type MutatingFunc func(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker)

// mutatingHandler is the only handler type a write route may have; the
// route-table test checks it.
type mutatingHandler struct {
	s *Server
	h MutatingFunc
	// admin makes the route an Admin view write (mutatingAdmin).
	admin bool
}

// mutating wraps a state-changing handler. Every non-GET route must be
// registered through it. In order, it limits the body to MaxWriteBodyBytes,
// checks where the request comes from (fromPublicOrigin: 503 while the
// portal's public URL is not configured, 403 when the request does not come
// from it), reviews the token again (AuthenticateFresh, no cached identity),
// checks the CSRF token bound to that identity and the browser's
// Sec-Fetch-Site (403 when they fail), and hands the handler only the
// FreshChecker view. Outside /api/ its refusals are the message page
// (refusal.go): a foreign origin and a failed CSRF check get the same
// "reload the page" sentence; only the log tells the causes apart.
func (s *Server) mutating(h MutatingFunc) http.Handler {
	return &mutatingHandler{s: s, h: h}
}

// mutatingAdmin is mutating for a write of the Admin view. Right after the
// fresh review of the token, and before the origin and CSRF checks, it asks
// IsAdminFresh: a user who is not an administrator gets 404, whatever the
// request carries, so the admin routes are not advertised. The handler may
// rely on the user being an administrator at the time of the request.
func (s *Server) mutatingAdmin(h MutatingFunc) http.Handler {
	return &mutatingHandler{s: s, h: h, admin: true}
}

func (m *mutatingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := m.s
	var id auth.Identity
	// handled: the handler ran, and logs its own refusals.
	handled := false
	if r.URL.Path == routeSignOut {
		// A sign-out that cannot be done leaves the user signed in: say so.
		rec := &statusRecorder{ResponseWriter: w}
		w = rec
		defer func() {
			if rec.code == http.StatusServiceUnavailable && !handled {
				s.log.Warn("sign-out failed with 503: the user stays signed in", "user", id.User)
			}
		}()
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxWriteBodyBytes)
	// No page posts multipart, and ParseForm, which the field cap reads,
	// does not parse it: a multipart body is refused before any parse.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); strings.HasPrefix(mt, "multipart/") {
		s.log.Info("write refused: a multipart body", "path", r.URL.Path)
		s.refuse(w, r, refusal{code: http.StatusUnsupportedMediaType, plain: "multipart bodies are not accepted", title: "Not possible here",
			text: "This address takes only the portal's own forms. Go back and use the page's own form."})
		return
	}
	sameOrigin := fromPublicOrigin(r, s.publicOrigin)
	authenticate := func() (auth.Identity, bool) {
		if !s.allowFreshReview(r, sameOrigin) {
			s.log.Info("write rate limit of a token exceeded", append([]any{"path", r.URL.Path}, s.claimedAttrs(r)...)...)
			w.Header().Set("Retry-After", "1")
			s.refuseTooMany(w, r)
			return auth.Identity{}, false
		}
		id, err := s.authn.AuthenticateFresh(r)
		if err != nil {
			s.log.Info("authentication refused", append([]any{"path", r.URL.Path, "reason", err.Error()}, s.claimedAttrs(r)...)...)
			s.refuseAuth(w, r, err)
			return auth.Identity{}, false
		}
		if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
			info.user = id.User
		}
		return id, true
	}
	if m.admin {
		var ok bool
		if id, ok = authenticate(); !ok {
			return
		}
		if !s.requireAdmin(w, r, id) {
			return
		}
	}
	if s.publicOrigin == "" {
		attrs := []any{"path", r.URL.Path}
		if m.admin {
			attrs = append(attrs, "user", id.User)
		} else {
			attrs = append(attrs, s.claimedAttrs(r)...)
		}
		s.log.Info("write refused: the portal's public URL is not configured", attrs...)
		s.renderWritesDisabled(w, r, id, m.admin)
		return
	}
	if !sameOrigin {
		attrs := []any{"path", r.URL.Path,
			"origin", len(r.Header.Values("Origin")) > 0, "referer", len(r.Header.Values("Referer")) > 0}
		if m.admin {
			// The administrator was authenticated before the origin check.
			attrs = append(attrs, "user", id.User)
		} else {
			attrs = append(attrs, s.claimedAttrs(r)...)
		}
		s.log.Info("cross-origin write refused", attrs...)
		s.refuseStale(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		return
	}
	if !m.admin {
		var ok bool
		if id, ok = authenticate(); !ok {
			return
		}
	}
	if err := s.csrf.Verify(r, id); err != nil {
		s.log.Info("csrf check failed", "path", r.URL.Path, "user", id.User, "reason", err.Error())
		s.refuseStale(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		return
	}
	// Parsed here once: ParseForm keeps its first result, so a handler that
	// parses again would not see the error.
	if err := r.ParseForm(); err != nil {
		s.log.Info("write refused: the form cannot be parsed", "path", r.URL.Path, "user", id.User, "error", err)
		s.refuseBadForm(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		return
	}
	if fieldTooLong(r.Form) {
		s.refuseFieldTooLong(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
		return
	}
	// A write, even one that failed half way, may change what the pages list
	// and what the version poll follows (the inventory's reservations).
	// Except one the rate limit refused (429): it never reached the API.
	rec := &statusRecorder{ResponseWriter: w}
	w = rec
	mark := &writeMark{}
	defer func() {
		// Only a request that sent a write expires the caches: a refused one
		// would let a person force re-lists by posting refused forms (F8).
		if mark.wrote.Load() {
			s.dropListings()
			s.inventory.Expire()
		}
		// F8: a request refused before any write to the API (validation, a
		// refused value) gives its token back, so a person fixing typos is
		// not locked out. A write that failed at the API, a page that
		// answered 2xx or 3xx, a 429 and a 5xx keep it: with the API degraded
		// the cap must hold.
		if mark.key != "" && !mark.wrote.Load() && rec.code >= http.StatusBadRequest && rec.code < http.StatusInternalServerError && rec.code != http.StatusTooManyRequests {
			s.limiter.refund(mark.key)
		}
	}()
	handled = true
	ctx := context.WithValue(auth.WithIdentity(r.Context(), id), writeMarkKey{}, mark)
	m.h(w, r.WithContext(ctx), id, freshView{checker: s.checker, namespaces: s.namespaces})
}

// writeMark follows one state-changing request: key is the bucket of the
// per-identity limit (allowWrite) the request took a token from, wrote is set
// when the request sent a write to the API (markWrite).
type writeMark struct {
	key   string
	wrote atomic.Bool
}

type writeMarkKey struct{}

// markWrite records that the request of ctx is about to write to the API. It
// runs before the call: a write the API refused still reached it.
func markWrite(ctx context.Context) {
	if m, ok := ctx.Value(writeMarkKey{}).(*writeMark); ok {
		m.wrote.Store(true)
	}
}

// markingKube is the Kube of the portal's writes: it marks the request before
// each write. Reads pass through. A new write method of Kube must be marked
// here too, or a failed write would get its token back.
type markingKube struct{ Kube }

func (k markingKube) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	markWrite(ctx)
	return k.Kube.Create(ctx, obj, opts...)
}

func (k markingKube) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	markWrite(ctx)
	return k.Kube.Delete(ctx, obj, opts...)
}

func (k markingKube) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	markWrite(ctx)
	return k.Kube.Patch(ctx, obj, patch, opts...)
}

func (k markingKube) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	markWrite(ctx)
	return k.Kube.Update(ctx, obj, opts...)
}

// markingInstallObject marks the request before the install object's patch.
type markingInstallObject struct{ InstallObjectClient }

func (c markingInstallObject) Patch(ctx context.Context, token string, patch []byte) error {
	markWrite(ctx)
	return c.InstallObjectClient.Patch(ctx, token, patch)
}

// allowFreshReview takes a token from the bucket a write counts against
// before its fresh token review, which costs two API calls (F7). The review
// is what tells who sends a request, so the limit cannot be keyed on the
// identity it returns. It is keyed instead on the identity an earlier review
// of the same token cached: a user's tokens share one bucket, which made-up
// tokens cannot evict. Every token without a cached identity shares one
// bucket for the whole portal (UnknownTokenReviewRateLimit), so a flood of
// made-up tokens costs at most that many reviews. A request from another
// origin (sameOrigin false) counts apart, so forged cross-site writes
// carrying a victim's token (an admin route reviews the token before the
// origin check) cannot drain the victim's bucket. A request without a
// well-formed token is refused by the review, which makes no API call for it.
func (s *Server) allowFreshReview(r *http.Request, sameOrigin bool) bool {
	tok, err := s.authn.Token(r)
	if err != nil {
		return true
	}
	id, ok := s.authn.CachedByKey(auth.TokenKey(tok))
	if !ok {
		return s.unknownLimiter.allow("")
	}
	key := id.Key()
	if !sameOrigin {
		key = "cross-origin\x00" + key
	}
	return s.reviewLimiter.allow(key)
}

// maxClaimedUserLog bounds the claimed user name written to a log line.
const maxClaimedUserLog = 64

// claimedAttrs returns the log attributes that say who a request claims to
// be, for a refusal that happens before the identity is authenticated:
//   - claimedUser is the first value of the proxy's user header, never
//     trusted and only logged (see sanitizeForLog); claimedUserCount is added
//     when the header is given more than once, which the authenticator refuses;
//   - tokenHash is the first 8 hex characters of auth.TokenKey of the token
//     (the token header or, when the portal accepts bearer tokens and the
//     header is absent, the bearer token), never the token. It is the prefix
//     of the key of the revocation set, so an operator can correlate them.
//
// An absent header adds no attribute.
func (s *Server) claimedAttrs(r *http.Request) []any {
	var attrs []any
	if s.cfg.UserHeader != "" {
		if us := r.Header.Values(s.cfg.UserHeader); len(us) > 0 {
			if us[0] != "" {
				attrs = append(attrs, "claimedUser", sanitizeForLog(us[0], maxClaimedUserLog))
			}
			if len(us) > 1 {
				attrs = append(attrs, "claimedUserCount", len(us))
			}
		}
	}
	name := s.cfg.TokenHeader
	if name == "" {
		name = auth.DefaultTokenHeader
	}
	t := r.Header.Get(name)
	if t == "" && len(r.Header.Values(name)) == 0 && s.cfg.AcceptBearer {
		if scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			t = tok
		}
	}
	if t != "" {
		attrs = append(attrs, "tokenHash", auth.TokenKey(t)[:8])
	}
	return attrs
}

// sanitizeForLog cuts an attacker-controlled value to at most limit bytes,
// dropping a character the cut would split, and replaces control characters,
// bidirectional and other invisible format characters, and invalid UTF-8 by
// "?". The JSON log handler escapes most of these already, but the value is
// also shown by log viewers and terminals, so it is kept plain.
func sanitizeForLog(v string, limit int) string {
	if len(v) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(v[cut]) {
			cut--
		}
		v = v[:cut]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Bidi_Control, r) ||
			r == utf8.RuneError || r == 0x2028 || r == 0x2029 || r == 0xfeff {
			return '?'
		}
		return r
	}, v)
}

// writesDisabledText is what a write answers, and what every page shows,
// while the portal does not know its public URL.
const writesDisabledText = "Writes are disabled: the portal does not know its public address. An administrator must set it; see the install guide."

// renderWritesDisabled answers a write with 503 and the message page while
// the public URL is not configured. id is empty when the request was not
// authenticated yet (the user routes check the origin first).
func (s *Server) renderWritesDisabled(w http.ResponseWriter, r *http.Request, id auth.Identity, admin bool) {
	s.renderStatus(w, r, http.StatusServiceUnavailable, "message", pageData{User: id.User, Admin: admin, Message: &messagePage{
		Title: "Writes disabled", Text: writesDisabledText, Back: routeInventory, BackText: "Back to the inventory",
	}})
}

// fromPublicOrigin reports whether a state-changing request comes from the
// portal's own pages, whose origin is want (canonical, from ParsePublicURL).
// The expected origin is configuration, never read from the request: Host
// and the X-Forwarded-* headers are not consulted (behind the proxy, Host is
// the portal's Service, and a client may set the others).
//
// The Origin header, when present, must be exactly one value equal to want
// once canonical ("null" and unparsable values are refused). When it is
// absent, the Referer must be present, one value, and its origin must equal
// want. Without either the request is refused: browsers send Origin on
// every POST, so the CSRF token is never the only defence.
func fromPublicOrigin(r *http.Request, want string) bool {
	if want == "" {
		return false
	}
	if vs := r.Header.Values("Origin"); len(vs) > 0 {
		if len(vs) != 1 {
			return false
		}
		got, ok := headerOrigin(vs[0])
		return ok && got == want
	}
	vs := r.Header.Values("Referer")
	if len(vs) != 1 {
		return false
	}
	u, err := url.Parse(vs[0])
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.User != nil {
		return false
	}
	got, ok := canonicalOrigin(u.Scheme, u.Host)
	return ok && got == want
}

// headerOrigin returns the canonical form of an Origin header value: a
// scheme (http or https), a host and an optional port, nothing else.
func headerOrigin(v string) (string, bool) {
	u, err := url.Parse(v)
	if err != nil || u.Opaque != "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	return canonicalOrigin(u.Scheme, u.Host)
}

// canonicalOrigin returns scheme://host[:port] with the scheme and host in
// lower case and the scheme's default port dropped. The scheme must be http
// or https and the host a DNS name or an IP address; the port, when given,
// a number from 1 to 65535.
func canonicalOrigin(scheme, hostport string) (string, bool) {
	scheme = strings.ToLower(scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}
	u := url.URL{Host: hostport}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if host == "" {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	} else if strings.ContainsAny(host, "[]:") || len(validation.IsDNS1123Subdomain(host)) > 0 {
		return "", false
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		port = strconv.FormatUint(n, 10)
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port == "" {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return scheme + "://" + host, true
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

// PublicURLEnv is the environment variable that gives the public URL when
// --public-url is empty (the Deployment sets it from a ConfigMap).
const PublicURLEnv = "PORTAL_PUBLIC_URL"

// ParsePublicURL checks the portal's public URL, the external URL of its
// Route (https://host[:port]: no path but "/", no query, fragment or user
// information), and returns its canonical origin. Surrounding white space
// is ignored.
func ParsePublicURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("the public URL is not set (--public-url or " + PublicURLEnv + ")")
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return "", fmt.Errorf("public URL %q is not a URL", s)
	case !strings.EqualFold(u.Scheme, "https"):
		return "", fmt.Errorf("public URL %q: the scheme must be https", s)
	case u.Opaque != "" || u.Host == "":
		return "", fmt.Errorf("public URL %q has no host", s)
	case u.User != nil:
		return "", fmt.Errorf("public URL %q must not hold user information", s)
	case (u.Path != "" && u.Path != "/") || u.RawPath != "":
		return "", fmt.Errorf("public URL %q must have no path", s)
	case u.RawQuery != "" || u.ForceQuery:
		return "", fmt.Errorf("public URL %q must have no query", s)
	case u.Fragment != "" || strings.Contains(s, "#"):
		return "", fmt.Errorf("public URL %q must have no fragment", s)
	}
	origin, ok := canonicalOrigin(u.Scheme, u.Host)
	if !ok {
		return "", fmt.Errorf("public URL %q: the host must be a DNS name or an IP address and the port a number from 1 to 65535", s)
	}
	return origin, nil
}
