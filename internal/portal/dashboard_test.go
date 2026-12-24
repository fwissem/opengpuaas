package portal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/fwissem/opengpuaas/internal/controller"
)

// The example Grafana dashboards (deploy/monitoring/grafana) are built only
// on the project's metrics and on up of its two scrape jobs, whose names are
// those of the metrics Services.
var (
	// dashboardFiles are the example dashboards and the variables each must
	// have, with their types.
	dashboardFiles = map[string]map[string]string{
		"opengpuaas-dashboard.json":         {"datasource": "datasource", "pool": "query", "namespace": "query"},
		"opengpuaas-billing-dashboard.json": {"datasource": "datasource", "month": "query", "team": "query", "pool": "query"},
	}
	scrapeJobs = []string{"opengpuaas-controller-metrics", "opengpuaas-portal-metrics"}
	// rateOfBillingFigure is rate(), irate() or increase() of a billing
	// metric: only its event counters (_total) may be read so, the figures
	// are gauges read by value.
	rateOfBillingFigure = regexp.MustCompile(`\b(?:rate|irate|increase)\(\s*(opengpuaas_billing_[a-z_]+)`)
)

type dashboardTarget struct {
	Expr       string `json:"expr"`
	RefID      string `json:"refId"`
	Datasource struct {
		Type string `json:"type"`
		UID  string `json:"uid"`
	} `json:"datasource"`
}

type dashboardPanel struct {
	Type    string            `json:"type"`
	Title   string            `json:"title"`
	Targets []dashboardTarget `json:"targets"`
	Panels  []dashboardPanel  `json:"panels"`
}

type dashboard struct {
	Title         string           `json:"title"`
	UID           string           `json:"uid"`
	SchemaVersion int              `json:"schemaVersion"`
	Panels        []dashboardPanel `json:"panels"`
	Templating    struct {
		List []struct {
			Name  string          `json:"name"`
			Type  string          `json:"type"`
			Query json.RawMessage `json:"query"`
		} `json:"list"`
	} `json:"templating"`
}

var (
	promString     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	promMatchers   = regexp.MustCompile(`\{[^{}]*\}`)
	promRange      = regexp.MustCompile(`\[[^\]]*\]|\boffset\s+[0-9a-z]+`)
	promGrouping   = regexp.MustCompile(`\b(?:by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)`)
	promIdentifier = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*(\s*\()?`)
	labelValues    = regexp.MustCompile(`^label_values\(\s*([A-Za-z_:][A-Za-z0-9_:]*)\s*,\s*[A-Za-z_][A-Za-z0-9_]*\s*\)$`)
	upSelector     = regexp.MustCompile(`\bup\{([^}]*)\}`)
)

// promKeywords are the PromQL words that are neither functions nor metrics.
var promKeywords = []string{"by", "without", "on", "ignoring", "group_left", "group_right", "bool", "and", "or", "unless", "offset", "inf", "nan"}

// metricNames returns the metric names a PromQL expression selects. Label
// values, matchers, ranges and grouping labels are removed first; a name
// followed by "(" is a function or an aggregation.
func metricNames(expr string) []string {
	s := promString.ReplaceAllString(expr, `""`)
	s = promMatchers.ReplaceAllString(s, " ")
	s = promRange.ReplaceAllString(s, " ")
	s = promGrouping.ReplaceAllString(s, " ")
	var out []string
	for _, m := range promIdentifier.FindAllStringSubmatch(s, -1) {
		if m[1] != "" || slices.Contains(promKeywords, strings.ToLower(m[0])) {
			continue
		}
		out = append(out, m[0])
	}
	return out
}

func TestMetricNamesOfExpressions(t *testing.T) {
	t.Parallel()
	for expr, want := range map[string][]string{
		`sum by (pool, le) (rate(a_bucket{pool=~"$pool"}[1h]))`:       {"a_bucket"},
		`histogram_quantile(0.9, sum by (le) (rate(b[5m])))`:          {"b"},
		`c{x="sum(d)"} / on (pool) e`:                                 {"c", "e"},
		`up{job=~"x|y"}`:                                              {"up"},
		`g > (g offset 1d or g * 0)`:                                  {"g", "g", "g"},
		`sum without (pod) (increase(f_total[$__rate_interval])) > 0`: {"f_total"},
	} {
		if got := metricNames(expr); !slices.Equal(got, want) {
			t.Errorf("metricNames(%q) = %v, want %v", expr, got, want)
		}
	}
}

// registeredNames are the series names the controller and the portal serve.
func registeredNames(t *testing.T) []string {
	t.Helper()
	names := controller.MetricNames()
	reg := prometheus.NewRegistry()
	if err := RegisterMetrics(reg); err != nil {
		t.Fatalf("register the portal's metrics: %v", err)
	}
	// A vector without a series is not gathered: observe one sample on each.
	httpRequestsTotal.WithLabelValues(routeMe, "200").Add(0)
	httpRequestDuration.WithLabelValues(routeMe).Observe(0)
	fenceGauge.WithLabelValues() // served only once read; its name exists
	// Without this line the series exists only after another test refused a
	// sign-out, and a guide naming it fails when run alone.
	signOutsRefused.WithLabelValues("other").Add(0)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, f := range families {
		names = append(names, f.GetName())
		if f.GetType() == dto.MetricType_HISTOGRAM {
			// A histogram is queried by its series.
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				names = append(names, f.GetName()+suffix)
			}
		}
	}
	return names
}

// TestDashboardUsesOnlyProjectMetrics checks that each example dashboard is
// valid JSON, reads its data source from the datasource variable, has its
// variables, and that every PromQL expression, variable queries included,
// selects only metrics the code registers, or up of the project's two scrape
// jobs, and never takes the rate of a billing figure.
func TestDashboardUsesOnlyProjectMetrics(t *testing.T) {
	// serial: gathers the package counters
	allowed := registeredNames(t)
	for file, vars := range dashboardFiles {
		t.Run(file, func(t *testing.T) {
			checkDashboard(t, filepath.Join("..", "..", "deploy", "monitoring", "grafana", file), vars, allowed)
		})
	}
}

func checkDashboard(t *testing.T, dashboardFile string, wantVars map[string]string, allowed []string) {
	t.Helper()
	data, err := os.ReadFile(dashboardFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("\r")) {
		t.Error("the dashboard has CR line endings")
	}
	if !json.Valid(data) {
		t.Fatal("the dashboard is not valid JSON")
	}
	var d dashboard
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.Title == "" || d.UID == "" || d.SchemaVersion < 36 {
		t.Errorf("title %q, uid %q, schemaVersion %d: want a title, a uid and a schema of Grafana 10 or later", d.Title, d.UID, d.SchemaVersion)
	}

	check := func(where, expr string) {
		for _, m := range rateOfBillingFigure.FindAllStringSubmatch(expr, -1) {
			if !strings.HasSuffix(m[1], "_total") {
				t.Errorf("%s: %q takes the rate of %s, a gauge read by value", where, expr, m[1])
			}
		}
		names := metricNames(expr)
		if len(names) == 0 {
			t.Errorf("%s: %q selects no metric", where, expr)
		}
		for _, n := range names {
			if n == "up" {
				continue
			}
			if !slices.Contains(allowed, n) {
				t.Errorf("%s: %q uses %s, which the code does not register", where, expr, n)
			}
		}
		for _, m := range upSelector.FindAllStringSubmatch(expr, -1) {
			for _, job := range scrapeJobs {
				if !strings.Contains(m[1], job) {
					t.Errorf("%s: %q does not limit up to the job %s", where, expr, job)
				}
			}
			if !strings.HasPrefix(strings.TrimSpace(m[1]), `job=~"`) || strings.Count(m[1], "|") != len(scrapeJobs)-1 {
				t.Errorf("%s: %q: up must be limited to job=~ the project's jobs only", where, expr)
			}
		}
		if slices.Contains(names, "up") && !upSelector.MatchString(expr) {
			t.Errorf("%s: %q uses up without a job selector", where, expr)
		}
	}

	vars := map[string]string{}
	for _, v := range d.Templating.List {
		vars[v.Name] = v.Type
		if v.Type != "query" {
			continue
		}
		var q struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(v.Query, &q); err != nil {
			t.Errorf("variable %s: query: %v", v.Name, err)
			continue
		}
		m := labelValues.FindStringSubmatch(q.Query)
		if m == nil {
			t.Errorf("variable %s: query %q is not label_values(metric, label)", v.Name, q.Query)
			continue
		}
		check("variable "+v.Name, m[1])
	}
	for name, typ := range wantVars {
		if vars[name] != typ {
			t.Errorf("variable %s has type %q, want %q", name, vars[name], typ)
		}
	}

	var walk func([]dashboardPanel)
	exprs := 0
	walk = func(ps []dashboardPanel) {
		for _, p := range ps {
			walk(p.Panels)
			if p.Type == "row" {
				continue
			}
			if len(p.Targets) == 0 {
				t.Errorf("panel %q has no query", p.Title)
			}
			for _, tg := range p.Targets {
				if tg.Datasource.Type != "prometheus" || tg.Datasource.UID != "${datasource}" {
					t.Errorf("panel %q, query %s: data source %+v, want the prometheus ${datasource} variable", p.Title, tg.RefID, tg.Datasource)
				}
				check("panel "+p.Title, tg.Expr)
				exprs++
			}
		}
	}
	walk(d.Panels)
	if exprs == 0 {
		t.Error("the dashboard has no query")
	}
}
