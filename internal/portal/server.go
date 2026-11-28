package portal

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
	"github.com/fwissem/dra-gpu-portal/internal/portal/ui"
)

// Timeouts and limits of every listener.
const (
	ReadHeaderTimeout = 5 * time.Second
	ReadTimeout       = 15 * time.Second
	WriteTimeout      = 30 * time.Second
	IdleTimeout       = 60 * time.Second
	MaxHeaderBytes    = 64 << 10
)

// Route names, the values of the route label of portal_http_requests_total.
// Paths that match no route share routeOther, so the label stays bounded.
const (
	routeMe         = "/api/v1/me"
	routeNamespaces = "/api/v1/namespaces"
	routeHealthz    = "/healthz"
	routeReadyz     = "/readyz"
	routeMetrics    = "/metrics"
	routeOther      = "other"
	// routeStaticLabel is the route label of every static file.
	routeStaticLabel = "/static/*"
)

var httpRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "portal_http_requests_total",
	Help: "HTTP requests served by the portal's user listener, by route and status code.",
}, []string{"route", "code"})

// RegisterMetrics registers the portal's metrics, and those of package auth,
// with reg.
func RegisterMetrics(reg prometheus.Registerer) error {
	if err := reg.Register(httpRequestsTotal); err != nil {
		return err
	}
	return auth.RegisterMetrics(reg)
}

// Server serves the portal's routes. Read routes (GET, HEAD) are in api and
// may use cached answers. Every non-GET route must be in writes and be
// registered through Server.mutating, which reviews the token again, checks
// the CSRF token and gives the handler only fresh checks.
type Server struct {
	cfg        Config
	authn      *auth.Authenticator
	checker    *auth.Checker
	namespaces *Namespaces
	csrf       *auth.CSRF
	inventory  *Inventory
	pages      map[string]*template.Template
	static     fs.FS
	log        *slog.Logger
	api        map[string]http.HandlerFunc
	// writes maps "METHOD /path" to a handler made by mutating.
	writes map[string]http.Handler
}

// NewServer returns a server for cfg, which must be valid.
// A template that does not parse is an error the caller must treat as fatal.
func NewServer(cfg Config, authn *auth.Authenticator, checker *auth.Checker, namespaces *Namespaces, csrf *auth.CSRF, inv *Inventory, log *slog.Logger) (*Server, error) {
	pages, err := parsePages(ui.Templates())
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, authn: authn, checker: checker, namespaces: namespaces, csrf: csrf, inventory: inv, pages: pages, static: ui.Static(), log: log}
	s.api = map[string]http.HandlerFunc{
		routeMe:           s.handleMe,
		routeNamespaces:   s.handleNamespaces,
		routeAPIInventory: s.handleInventoryAPI,
		routeInventory:    s.handleInventoryPage,
		routeRoot:         s.handleRoot,
	}
	// No state-changing route yet; the forms of P3 add theirs here, each
	// through s.mutating.
	s.writes = map[string]http.Handler{}
	return s, nil
}

// NewHTTPServer returns an http.Server for addr with the portal's timeouts
// and header limit.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: ReadHeaderTimeout,
		ReadTimeout:       ReadTimeout,
		WriteTimeout:      WriteTimeout,
		IdleTimeout:       IdleTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
	}
}

// Handler returns the handler of the user listener. Every route needs an
// identity except the static files under /static/ (they hold nothing of the
// cluster, and the assets of a page must load whatever the state of the
// login); an unknown path is 404; a method other than GET or HEAD is 405 (state-changing routes, and their CSRF check, come with the forms).
func (s *Server) Handler() http.Handler {
	return securityHeaders(s.logRequests(http.HandlerFunc(s.route)))
}

// ProbeHandler returns the handler of the health probe listener.
func ProbeHandler() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	}
	mux.HandleFunc("GET "+routeHealthz, ok)
	mux.HandleFunc("GET "+routeReadyz, ok)
	return securityHeaders(mux)
}

// MetricsHandler returns the handler of the metrics listener, serving g.
func MetricsHandler(g prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET "+routeMetrics, promhttp.HandlerFor(g, promhttp.HandlerOpts{}))
	return securityHeaders(mux)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, routeStatic) {
		s.handleStatic(w, r)
		return
	}
	// A path that is neither an API path nor a route is 404 before any
	// identity is asked for.
	if !strings.HasPrefix(r.URL.Path, "/api/") && s.allowed(r.URL.Path) == "" {
		plain(w, http.StatusNotFound, "not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if h, ok := s.writes[r.Method+" "+r.URL.Path]; ok {
			h.ServeHTTP(w, r)
			return
		}
	}
	h, known := s.api[r.URL.Path]
	s.authn.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := auth.FromContext(r.Context())
		if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
			info.user = id.User
		}
		allow := s.allowed(r.URL.Path)
		switch {
		case allow == "":
			plain(w, http.StatusNotFound, "not found")
		case !known || (r.Method != http.MethodGet && r.Method != http.MethodHead):
			w.Header().Set("Allow", allow)
			plain(w, http.StatusMethodNotAllowed, "method not allowed")
		default:
			h(w, r)
		}
	}), func(r *http.Request, err error) {
		// The reason never holds the token.
		s.log.Info("authentication refused", "path", r.URL.Path, "reason", err.Error())
	}).ServeHTTP(w, r)
}

// allowed returns the methods path accepts, as an Allow header value, or ""
// when no route has that path.
func (s *Server) allowed(path string) string {
	var methods []string
	if _, ok := s.api[path]; ok {
		methods = append(methods, http.MethodGet, http.MethodHead)
	}
	var writes []string
	for k := range s.writes {
		if m, p, _ := strings.Cut(k, " "); p == path {
			writes = append(writes, m)
		}
	}
	slices.Sort(writes)
	return strings.Join(append(methods, writes...), ", ")
}

// routeName is the route label of path: the path of a route, or routeOther.
func (s *Server) routeName(path string) string {
	if strings.HasPrefix(path, routeStatic) {
		return routeStaticLabel
	}
	if s.allowed(path) != "" {
		return path
	}
	return routeOther
}

type meResponse struct {
	User   string   `json:"user"`
	Groups []string `json:"groups"`
	Admin  bool     `json:"admin"`
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		// Treated as not an administrator.
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	writeJSON(w, meResponse{User: id.User, Groups: id.Groups, Admin: admin})
}

type namespacesResponse struct {
	Namespaces []Namespace `json:"namespaces"`
}

func (s *Server) handleNamespaces(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	list, err := s.namespaces.UserNamespaces(r.Context(), id)
	if err != nil {
		s.log.Error("namespace listing failed", "user", id.User, "error", err)
		if errors.Is(err, ErrIncomplete) {
			// A partial list would hide namespaces the user has.
			plain(w, http.StatusServiceUnavailable, "service unavailable")
			return
		}
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, namespacesResponse{Namespaces: list})
}

func writeJSON(w http.ResponseWriter, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(append(body, '\n'))
}

func plain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(msg + "\n"))
}

// securityHeaders sets the security headers on every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type requestInfoKey struct{}

// requestInfo collects what the request log needs from inner handlers.
type requestInfo struct {
	user string
}

// statusRecorder remembers the status code written.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// logRequests logs one line per request (method, path, status, duration and
// user, never headers, cookies or the query string) and counts it.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		info := &requestInfo{}
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info)))
		if rec.code == 0 {
			rec.code = http.StatusOK
		}
		httpRequestsTotal.WithLabelValues(s.routeName(r.URL.Path), strconv.Itoa(rec.code)).Inc()
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.code,
			"duration", time.Since(start).String(), "user", info.user)
	})
}
