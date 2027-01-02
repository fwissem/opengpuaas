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
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/metricsauth"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// Timeouts and limits of every listener.
const (
	ReadHeaderTimeout = 5 * time.Second
	ReadTimeout       = 15 * time.Second
	WriteTimeout      = 30 * time.Second
	IdleTimeout       = 60 * time.Second
	MaxHeaderBytes    = 64 << 10
)

// Route names, the values of the route label of portal_http_requests_total
// and portal_http_request_duration_seconds.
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
	// routeFavicon is the icon browsers ask for by themselves.
	routeFavicon = "/favicon.ico"
)

// httpRequestsTotal counts the requests of the user listener.
//
// PromQL: sum by (code) (rate(portal_http_requests_total[5m]))
// Alert idea: the share of 5xx answers above 5% for 10 minutes,
// sum(rate(portal_http_requests_total{code=~"5.."}[5m])) /
// sum(rate(portal_http_requests_total[5m])) > 0.05.
var httpRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "portal_http_requests_total",
	Help: "HTTP requests served by the portal's user listener, by route and status code.",
}, []string{"route", "code"})

// httpRequestDuration is the time the user listener takes to answer a
// request, by route only (the fixed set of route names above; no status,
// user, namespace or path label, so the series stay few). The buckets run
// from 5 ms to 10 s, for server-rendered pages.
//
// PromQL (p95 of the Admin page over 5 minutes):
//
//	histogram_quantile(0.95, sum by (le) (rate(portal_http_request_duration_seconds_bucket{route="/admin"}[5m])))
//
// Alert idea: that p95 above 2 s for 10 minutes means a slow Admin page.
var httpRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "portal_http_request_duration_seconds",
	Help:    "Time the portal's user listener takes to answer a request, by route.",
	Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
}, []string{"route"})

// RegisterMetrics registers the portal's metrics, and those of package auth,
// with reg.
func RegisterMetrics(reg prometheus.Registerer) error {
	if err := reg.Register(httpRequestsTotal); err != nil {
		return err
	}
	if err := reg.Register(httpRequestDuration); err != nil {
		return err
	}
	if err := reg.Register(fenceGauge); err != nil {
		return err
	}
	if err := reg.Register(signOutsRefused); err != nil {
		return err
	}
	// Every reason is served at 0 from the start: increase() over a series
	// that appears at its first increment misses that first refusal.
	for _, reason := range []string{"user", "list", "other"} {
		signOutsRefused.WithLabelValues(reason)
	}
	return auth.RegisterMetrics(reg)
}

// Kube is what the portal needs of the API: reads, and the GPUReservation
// writes it makes on a user's behalf after checking the user. A
// controller-runtime client.Client is one.
//
// The Admin view also writes Events through it, after IsAdminFresh, and the
// spec of a GPUPool (Update) and of a GPUTeam (Create on a first save, Update).
// It never writes a Namespace or a ResourceQuota, a status, or deletes a
// GPUPool or a GPUTeam: the ClusterRole grants no more.
type Kube interface {
	client.Reader
	Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error
	Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
	Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error
	Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error
}

// Server serves the portal's routes. Read routes (GET, HEAD) are in api and
// may use cached answers. Every non-GET route must be in writes and be
// registered through Server.mutating, which reviews the token again, checks
// the CSRF token and gives the handler only fresh checks. A route path may
// hold {name} segments (see matchRoute); the handler reads them with
// r.PathValue.
type Server struct {
	cfg        Config
	authn      *auth.Authenticator
	checker    *auth.Checker
	namespaces *Namespaces
	csrf       *auth.CSRF
	inventory  *Inventory
	kube       Kube
	limiter    *rateLimiter
	// reviewLimiter and unknownLimiter bound the writes sent before their
	// fresh token review: per cached identity, and all tokens without one
	// together (mutating.go).
	reviewLimiter, unknownLimiter *rateLimiter
	// signOutFullLogged is when a full sign-out list was last logged
	// (signout.go), in Unix nanoseconds.
	signOutFullLogged atomic.Int64
	// billingLimiter bounds the billing requests of one identity
	// (billing.go).
	billingLimiter *rateLimiter
	// namespacesLimiter bounds the loads of My reservations of one identity
	// (assignments.go).
	namespacesLimiter *rateLimiter
	// publicOrigin is the canonical origin of cfg.PublicURL, the only one
	// writes are accepted from; empty when the URL is missing or invalid,
	// and writes then answer 503 (mutating.go).
	publicOrigin string
	// history is the cache of the Admin view's history (admin.go).
	history historyCache
	// historyTime bounds the wait for the history, less than a request's.
	historyTime time.Duration
	// eventTurn is held by the one event list the portal reads at a time
	// (observe_events.go).
	eventTurn chan struct{}
	// waiting is the count of the Lifetime requests waiting for a decision,
	// shown on every administrator page (admin_approvals.go).
	waiting waitingCount
	// listings are the cluster-wide lists of My reservations (assignments.go).
	listings listingCache
	// teamSets are the readers' teams of the Inventory and the pools whose
	// card nodes they see (readerTeams), kept per identity for the access
	// cache's TTL.
	teamSets *auth.Cache[*readerTeamSet]
	// liveSets are the users' last warm answers of the version poll
	// (live.go), kept per identity for liveSetTTL.
	liveSets *auth.Cache[*liveSet]
	// listingKeys are the keys of the namespace listings (listingTeamKeys).
	listingKeys keysCache
	// patchNamespace writes a namespace's labels with an administrator's
	// own token (the Namespaces page); nil writes none.
	patchNamespace NamespacePatcher
	// installObject reads and writes the OpenGPUaaS with an administrator's
	// own token (the MIG switch of the Settings page); nil writes nothing.
	installObject InstallObjectClient
	// nodes reads and labels the GPU nodes with an administrator's own token
	// (the node switch of Pools and cards); nil writes nothing.
	nodes NodeClient
	// poolClasses lists the managed pools with an administrator's own token;
	// nil lists none.
	poolClasses PoolClassLister
	// poolJudge says before a write what the operator would, and poolWriter
	// writes a managed pool; both with that token (SetPoolClasses).
	poolJudge  *PoolProposer
	poolWriter *PoolClassWriter
	// clusterVersion reads the cluster's Kubernetes version (the MIG switch).
	clusterVersion ClusterVersion
	now            func() time.Time
	// billing reads the billing records (billing.go); nil without an
	// application namespace.
	billing billing.Store
	// billingRecords caches each month's records (billing.go).
	billingRecords billingCache
	pages          map[string]*template.Template
	static         fs.FS
	log            *slog.Logger
	api            map[string]http.HandlerFunc
	// writes maps "METHOD /path" to a handler made by mutating.
	writes map[string]http.Handler
}

// NewServer returns a server for cfg, which must be valid.
// A template that does not parse is an error the caller must treat as fatal.
// kube reads the objects behind the pages and makes the GPUReservation
// writes.
func NewServer(cfg Config, authn *auth.Authenticator, checker *auth.Checker, namespaces *Namespaces, csrf *auth.CSRF, inv *Inventory, kube Kube, log *slog.Logger) (*Server, error) {
	pages, err := parsePages(ui.Templates())
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, authn: authn, checker: checker, namespaces: namespaces, csrf: csrf, inventory: inv, kube: markingKube{Kube: kube},
		now: time.Now, pages: pages, static: ui.Static(), log: log, eventTurn: make(chan struct{}, 1),
		history: historyCache{turn: make(chan struct{}, 1)}, historyTime: historyReadTime}
	// One reader of the team label keys: a finder made without keys lists
	// by the server's.
	if namespaces != nil && namespaces.keys == nil {
		namespaces.keys = s.listingTeamKeys
	}
	s.publicOrigin, _ = ParsePublicURL(cfg.PublicURL)
	clock := func() time.Time { return s.now() }
	s.limiter = newRateLimiter(WriteRateLimit, WriteRateWindow, maxRateBuckets, clock)
	s.reviewLimiter = newRateLimiter(TokenWriteRateLimit, WriteRateWindow, maxRateBuckets, clock)
	s.unknownLimiter = newRateLimiter(UnknownTokenReviewRateLimit, WriteRateWindow, 1, clock)
	s.billingLimiter = newRateLimiter(BillingReadRateLimit, time.Minute, maxRateBuckets, clock)
	s.namespacesLimiter = newRateLimiter(NamespacesReadRateLimit, namespacesReadWindow, maxRateBuckets, clock)
	s.teamSets = auth.NewCache[*readerTeamSet](cfg.SARCacheTTL, auth.DefaultCacheSize, clock)
	s.liveSets = auth.NewCache[*liveSet](liveSetTTL, auth.DefaultCacheSize, clock)
	s.api = map[string]http.HandlerFunc{
		routeMe:             s.handleMe,
		routeNamespaces:     s.handleNamespaces,
		routeAPIInventory:   s.handleInventoryAPI,
		routeVersion:        s.handleVersionAPI,
		routeInventory:      s.handleInventoryPage,
		routeRoot:           s.handleRoot,
		routeNamespacesPage: s.handleNamespacesPage,
		routeAssign:         s.handleAssignPage,
		routeAPIAssignments: s.handleAssignmentsAPI,
		routeRelease:        s.handleReleaseConfirm,
		routeSignOut:        s.handleSignOutPage,
		routeHelp:           s.handleHelpPage,
		// The Admin view: route checks IsAdminFresh first (404 otherwise).
		routeAdmin:                s.handleAdminPage,
		routeAdminHome:            s.handleAdminHomePage,
		routeAdminOverview:        redirectTo(routeObserveTime),
		routeAdminDelete:          s.handleAdminDeleteConfirm,
		routeAdminReclaim:         s.handleAdminReclaimConfirm,
		routeAdminFragmentation:   redirectTo(routeObserveCards),
		routeAdminPools:           s.handleAdminPoolsPage,
		routeAdminTeams:           redirectTo(routeAdminTeamsNamespaces + "#teams"),
		routeAdminTeamsNamespaces: s.handleAdminTeamsNamespacesPage,
		routeAdminTeam:            s.handleAdminTeamPage,
		routeAdminSettings:        s.handleAdminSettingsPage,
		routeAdminSettingsPreview: s.handleAdminSettingsPreview,
		routeAdminSettingsMIG:     s.handleAdminSettingsMIGConfirm,
		routeAdminNode:            s.handleAdminNodeConfirm,
		routeAdminApprovals:       s.handleAdminApprovalsPage,
		routeAdminLifetime:        s.handleAdminLifetimeConfirm,
		routeAdminNamespaces:      redirectTo(routeAdminTeamsNamespaces + "#namespaces"),
		routeAdminGuide:           s.handleAdminGuidePage,
		// Past reservations, from the billing records (admin_past.go).
		routeAdminPast: s.handleAdminPastPage,
		// Observe (F3): the fleet, its cards, one card, the problems and the pools
		// over time, read only.
		routeObserve:         s.handleObservePage,
		routeObserveCards:    s.handleObserveCardsPage,
		routeObserveCard:     s.handleObserveCardPage,
		routeObserveProblems: s.handleObserveProblemsPage,
		routeObserveTime:     s.handleObserveTimePage,
		// Their tables as CSV files (observe_files.go).
		routeObserveModelsCSV:   s.handleObserveFile(observeTableModels),
		routeObserveOutsideCSV:  s.handleObserveFile(observeTableOutside),
		routeObserveCardsCSV:    s.handleObserveFile(observeTableCards),
		routeObserveProblemsCSV: s.handleObserveFile(observeTableProblems),
		routeObserveSlicesCSV:   s.handleObserveFile(observeTableSlices),
		routeObserveEventsCSV:   s.handleObserveFile(observeTableEvents),
		// Those of Over time (observe_time_files.go).
		routeObserveHoursCSV: s.handleObserveTimeFile(observeTableHours),
		routeObserveDaysCSV:  s.handleObserveTimeFile(observeTableDays),
		routeObserveTeamsCSV: s.handleObserveTimeFile(observeTableTeams),
		routeObserveUsageCSV: s.handleObserveUsageFile,
		// The billing report and its files (decision 16), read only; each
		// handler checks who may read whose figures (billing.go).
		routeBilling:                  s.handleBillingPage,
		routeAdminBilling:             redirectBilling,
		routeAdminUsage:               s.handleAdminBillingPage,
		routeBillingTeam:              s.handleBillingTeam(billingFile{}),
		routeBillingTeamReportCSV:     s.handleBillingTeam(billingFile{ext: "csv"}),
		routeBillingTeamReportJSON:    s.handleBillingTeam(billingFile{ext: "json"}),
		routeBillingTeamIntervalsCSV:  s.handleBillingTeam(billingFile{intervals: true, ext: "csv"}),
		routeBillingTeamIntervalsJSON: s.handleBillingTeam(billingFile{intervals: true, ext: "json"}),
		routeBillingOrganisations:     s.handleBillingOrganisations,
		routeBillingIntervalsCSV:      s.handleBillingIntervals("csv"),
		routeBillingIntervalsJSON:     s.handleBillingIntervals("json"),
	}
	// The page of a managed pool, where there can be one: elsewhere its address
	// is unknown to everybody.
	if cfg.ManagedPoolsSet {
		s.api[routeAdminPool] = s.handleAdminPoolPage
		s.api[routeAdminNewPool] = s.handleNewPoolPage
	}
	for path := range userTopics() {
		s.api[path] = s.handleHelpPage
	}
	for path := range adminTopics() {
		s.api[path] = s.handleAdminGuidePage
	}
	// The billing records, read in the application namespace only, from the
	// API server (kube reads no cache).
	if ns := cfg.PolicyParams.Namespace; ns != "" {
		s.billing = &billing.CRStore{Reader: kube, Namespace: ns, Now: func() time.Time { return s.now() }}
	}
	// Every state-changing route, each through s.mutating (s.mutatingAdmin
	// for the Admin view).
	s.writes = map[string]http.Handler{
		http.MethodPost + " " + routeAssign:      s.mutating(s.handleAssign),
		http.MethodPost + " " + routeRelease:     s.mutating(s.handleRelease),
		http.MethodPost + " " + routeRenew:       s.mutating(s.handleRenew),
		http.MethodPost + " " + routeExtend:      s.mutating(s.handleExtend),
		http.MethodPost + " " + routeLifetime:    s.mutating(s.handleLifetime),
		http.MethodPost + " " + routeSignOut:     s.mutating(s.handleSignOut),
		http.MethodPost + " " + routeAdminRenew:  s.mutatingAdmin(s.handleAdminRenew),
		http.MethodPost + " " + routeAdminDelete: s.mutatingAdmin(s.handleAdminDelete),
		// Reclaim now: the annotation, then the delete.
		http.MethodPost + " " + routeAdminReclaim: s.mutatingAdmin(s.handleAdminReclaim),
		// The Pools and Teams pages: the spec of a GPUPool or a GPUTeam.
		http.MethodPost + " " + routeAdminPool:          s.mutatingAdmin(s.handleAdminPoolSave),
		http.MethodPost + " " + routeAdminTeamEnabled:   s.mutatingAdmin(s.handleAdminTeamEnabled),
		http.MethodPost + " " + routeAdminTeamPool:      s.mutatingAdmin(s.handleAdminTeamPoolSave),
		http.MethodPost + " " + routeAdminTeamPoolReset: s.mutatingAdmin(s.handleAdminTeamPoolReset),
		http.MethodPost + " " + routeAdminTeamPoolsOff:  s.mutatingAdmin(s.handleAdminTeamPoolsOff),
		http.MethodPost + " " + routeAdminTeamPoolsOn:   s.mutatingAdmin(s.handleAdminTeamPoolsOn),
		// The Approvals page and the direct switch: spec.approval (and kind)
		// of a GPUReservation, by the portal for the administrator.
		http.MethodPost + " " + routeAdminApprove:  s.mutatingAdmin(s.handleAdminApprove),
		http.MethodPost + " " + routeAdminRefuse:   s.mutatingAdmin(s.handleAdminRefuse),
		http.MethodPost + " " + routeAdminLifetime: s.mutatingAdmin(s.handleAdminMakeLifetime),
		// The Namespaces page: a namespace's labels, written with the
		// administrator's own token (decision 24).
		http.MethodPost + " " + routeAdminNamespace: s.mutatingAdmin(s.handleAdminNamespaceSave),
		// Settings changes use the administrator's own token. The notification
		// preview only renders the confirmation form.
		http.MethodPost + " " + routeNoticePreview:    s.mutatingAdmin(s.handleNotificationSettings),
		http.MethodPost + " " + routeNoticeApply:      s.mutatingAdmin(s.handleNotificationSettings),
		http.MethodPost + " " + routeAdminSettingsMIG: s.mutatingAdmin(s.handleAdminSettingsMIG),
		// The node switch of Pools and cards: the node label
		// opengpuaas.io/managed, written with the administrator's own token
		// (decision 91).
		http.MethodPost + " " + routeAdminNode: s.mutatingAdmin(s.handleAdminNodeSwitch),
	}
	// A managed pool, written with the administrator's own token.
	if cfg.ManagedPoolsSet {
		s.writes[http.MethodPost+" "+routeAdminNewPool] = s.mutatingAdmin(s.handleNewPool)
		s.writes[http.MethodPost+" "+routeAdminPoolNodes] = s.mutatingAdmin(s.handlePoolNodes)
		s.writes[http.MethodPost+" "+routeAdminPoolDelete] = s.mutatingAdmin(s.handlePoolDelete)
	}
	return s, nil
}

// maxRoutePath bounds the path matched against a route pattern; the longest
// route path, with a namespace and a 253-byte name, is under 400 bytes.
const maxRoutePath = 2048

// matchRoute matches path against a route pattern, whose segments are
// literal or {name} (exactly one non-empty segment). It returns the values
// of the named segments, in order, as name, value pairs.
func matchRoute(pattern, path string) ([]string, bool) {
	if !strings.Contains(pattern, "{") {
		return nil, pattern == path
	}
	// Counted, not split: a long path is never split once per pattern (F12).
	if len(path) > maxRoutePath || strings.Count(path, "/") != strings.Count(pattern, "/") {
		return nil, false
	}
	ps, xs := strings.Split(pattern, "/"), strings.Split(path, "/")
	var vals []string
	for i, p := range ps {
		if name, ok := strings.CutPrefix(p, "{"); ok && strings.HasSuffix(name, "}") {
			if xs[i] == "" {
				return nil, false
			}
			vals = append(vals, strings.TrimSuffix(name, "}"), xs[i])
			continue
		}
		if p != xs[i] {
			return nil, false
		}
	}
	return vals, true
}

// lookupRoute finds the route of path in a table keyed by prefix+pattern:
// an exact pattern first, then one with named segments (the tables are
// small and their patterns do not overlap).
func lookupRoute[H any](table map[string]H, prefix, path string) (h H, pattern string, vals []string, ok bool) {
	if h, ok := table[prefix+path]; ok {
		return h, path, nil, true
	}
	for k, h := range table {
		p, found := strings.CutPrefix(k, prefix)
		if !found || !strings.Contains(p, "{") {
			continue
		}
		if vals, ok := matchRoute(p, path); ok {
			return h, p, vals, true
		}
	}
	return h, "", nil, false
}

func setPathValues(r *http.Request, vals []string) {
	for i := 0; i+1 < len(vals); i += 2 {
		r.SetPathValue(vals[i], vals[i+1])
	}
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
// login); an unknown path is 404; a method the path's routes do not take is
// 405. A refused identity is answered by refuseIdentity: a browser page
// request is sent to sign out and log in again, anything else gets 401 (503
// when the identity could not be established).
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

// GuardedMetricsHandler returns MetricsHandler(g) behind guard: every
// request, whatever its path, needs a bearer token allowed to get its
// non-resource URL. The metrics listener serves it over TLS.
func GuardedMetricsHandler(g prometheus.Gatherer, guard *metricsauth.Guard) http.Handler {
	return securityHeaders(guard.Wrap(MetricsHandler(g)))
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, routeStatic) {
		s.handleStatic(w, r)
		return
	}
	if r.URL.Path == routeFavicon {
		s.handleFavicon(w, r)
		return
	}
	// A path that is neither an API path nor a route is 404 before any
	// identity is asked for.
	if !strings.HasPrefix(r.URL.Path, "/api/") && s.allowed(r.URL.Path) == "" {
		s.refuseNotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if h, _, vals, ok := lookupRoute(s.writes, r.Method+" ", r.URL.Path); ok {
			setPathValues(r, vals)
			h.ServeHTTP(w, r)
			return
		}
	}
	h, _, vals, known := lookupRoute(s.api, "", r.URL.Path)
	setPathValues(r, vals)
	id, err := s.authn.Authenticate(r)
	if err != nil {
		s.refuseIdentity(w, r, err)
		return
	}
	clearRelogin(w, r)
	r = r.WithContext(auth.WithIdentity(r.Context(), id))
	if info, ok := r.Context().Value(requestInfoKey{}).(*requestInfo); ok {
		info.user = id.User
	}
	allow := s.allowed(r.URL.Path)
	// An Admin view path answers 404 to anyone but an administrator,
	// whatever the method, so the surface is not advertised.
	if allow != "" && isAdminPath(r.URL.Path) && !s.requireAdmin(w, r, id) {
		return
	}
	switch {
	case allow == "":
		s.refuseNotFound(w, r)
	case !known && isAdminPath(r.URL.Path) && (r.Method == http.MethodGet || r.Method == http.MethodHead) && s.unknownPostOnlyObject(r):
		s.refuseNotFound(w, r)
	case !known || (r.Method != http.MethodGet && r.Method != http.MethodHead):
		w.Header().Set("Allow", allow)
		s.refuseMethod(w, r)
	case fieldTooLong(r.URL.Query()):
		// A write's query is in the form the write guard caps.
		s.refuseFieldTooLong(w, r)
	default:
		h(w, r)
	}
}

// allowed returns the methods path accepts, as an Allow header value, or ""
// when no route has that path.
func (s *Server) allowed(path string) string {
	var methods []string
	if _, _, _, ok := lookupRoute(s.api, "", path); ok {
		methods = append(methods, http.MethodGet, http.MethodHead)
	}
	var writes []string
	for k := range s.writes {
		m, p, _ := strings.Cut(k, " ")
		if _, ok := matchRoute(p, path); ok && !slices.Contains(writes, m) {
			writes = append(writes, m)
		}
	}
	slices.Sort(writes)
	return strings.Join(append(methods, writes...), ", ")
}

// routeName is the route label of path: the pattern of its route (never
// the names in it, so the label stays bounded), or routeOther.
func (s *Server) routeName(path string) string {
	if strings.HasPrefix(path, routeStatic) {
		return routeStaticLabel
	}
	if path == routeFavicon {
		return routeFavicon
	}
	if _, p, _, ok := lookupRoute(s.api, "", path); ok {
		return p
	}
	for k := range s.writes {
		_, p, _ := strings.Cut(k, " ")
		if _, ok := matchRoute(p, path); ok {
			return p
		}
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
			s.refuseUnavailable(w, r)
			return
		}
		s.refuseInternal(w, r)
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

// pageCSP is the Content-Security-Policy of every response.
const pageCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

// securityHeaders sets the security headers on every response.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pageCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: under no-referrer browsers send
		// "Origin: null" on a form POST, which the write guard must refuse
		// (fromPublicOrigin). Other sites still get no Referer.
		h.Set("Referrer-Policy", "same-origin")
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
		elapsed := time.Since(start)
		route := s.routeName(r.URL.Path)
		httpRequestsTotal.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		httpRequestDuration.WithLabelValues(route).Observe(elapsed.Seconds())
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.code,
			"duration", elapsed.String(), "user", info.user)
	})
}
