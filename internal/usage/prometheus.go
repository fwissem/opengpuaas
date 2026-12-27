package usage

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Defaults of the Prometheus source. The tenancy port 9092 of the Thanos
// querier answers a query for the one namespace of its namespace parameter
// when the token may read that namespace's metrics; the DCGM exporter of
// the NVIDIA GPU Operator runs in nvidia-gpu-operator. Both to confirm on
// real GPUs (step 9).
const (
	DefaultPrometheusURL       = "https://thanos-querier.openshift-monitoring.svc:9092"
	DefaultPrometheusNamespace = "nvidia-gpu-operator"
	// ServiceCAFile is the service CA OpenShift adds to the ServiceAccount
	// volume of every pod, which signs the querier's serving certificate.
	ServiceCAFile = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"
)

const (
	// defaultTokenFile is the pod's projected ServiceAccount token.
	defaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: the path of the pod's token file, not a credential
	// maxResponseBytes bounds one answer of the querier.
	maxResponseBytes = 16 << 20
	// requestTimeout bounds one query when the caller's context does not;
	// the poller bounds the whole poll to the same.
	requestTimeout = 20 * time.Second
	// scrapeSlack widens each query's range by one scrape interval of the
	// exporter, so that samples near the edge of two polls, ingested late or
	// stamped by a skewed clock, fall in at least one window: the overlap can
	// only add activity. The exporter's interval is to confirm at step 9.
	scrapeSlack = 30 * time.Second
)

// ScrapeSlack is how far before a window's start the Prometheus source's
// queries reach.
const ScrapeSlack = scrapeSlack

// PrometheusConfig is where and how the Prometheus source reads.
type PrometheusConfig struct {
	// URL is the querier: https, or http on a loopback host.
	URL string
	// Namespace is the DCGM exporter's namespace, a DNS label: the constant
	// label filter of every query.
	Namespace string
	// CAFile holds the PEM certificates that may sign the querier's
	// certificate (https only), read once by NewPrometheus. Empty:
	// ServiceCAFile.
	CAFile string
	// TokenFile holds the bearer token, read at every Read. Empty: the pod's
	// ServiceAccount token.
	TokenFile string
}

// Prometheus reads the NVIDIA DCGM exporter's series through a Prometheus
// HTTP API (the Thanos querier on OpenShift): three instant queries per
// Read, fixed but for the namespace and the window. Its read right ships in
// the kustomize component deploy/components/activity-prometheus.
type Prometheus struct {
	client    *http.Client
	endpoint  *url.URL // the query API
	namespace string
	tokenFile string
}

var _ Source = (*Prometheus)(nil)

// ValidatePrometheus checks the querier's URL and the exporter's namespace:
// the namespace is a DNS label (it enters the queries), the URL is https, or
// http on a loopback host, with a host and no credentials, query or
// fragment.
func ValidatePrometheus(rawURL, namespace string) error {
	_, err := parseTarget(rawURL, namespace)
	return err
}

// RedactURL is a URL as logs and errors may show it: its password replaced,
// or a placeholder when it does not parse (the raw text may hold one).
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(not a URL)"
	}
	return u.Redacted()
}

func parseTarget(rawURL, namespace string) (*url.URL, error) {
	if msgs := validation.IsDNS1123Label(namespace); len(msgs) > 0 {
		return nil, fmt.Errorf("activity namespace %q: %s", namespace, strings.Join(msgs, "; "))
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		// The *url.Error repeats the raw URL; its cause does not.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("activity url is not a URL: %w", err)
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	switch {
	case u.Scheme != "https" && (u.Scheme != "http" || !loopback):
		return nil, fmt.Errorf("activity url %q: want https (http only on a loopback host)", u.Redacted())
	case host == "":
		return nil, fmt.Errorf("activity url %q has no host", u.Redacted())
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, fmt.Errorf("activity url %q: want no credentials, query or fragment", u.Redacted())
	}
	return u.JoinPath("api", "v1", "query"), nil
}

// NewPrometheus returns the source of c. It reads the CA file once; the
// token is read at every Read.
func NewPrometheus(c PrometheusConfig) (*Prometheus, error) {
	endpoint, err := parseTarget(c.URL, c.Namespace)
	if err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if endpoint.Scheme == "https" {
		caFile := cmp.Or(c.CAFile, ServiceCAFile)
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the path is the administrator's --activity-ca-file or the service CA
		if err != nil {
			return nil, fmt.Errorf("activity ca: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("activity ca %s holds no PEM certificate", caFile)
		}
	}
	return &Prometheus{
		client: &http.Client{
			// Proxy is nil: the querier is a cluster service, and the
			// token goes to it alone.
			Transport: &http.Transport{
				TLSClientConfig:     tlsConfig,
				MaxIdleConns:        2,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
			Timeout: requestTimeout,
			// A redirect would carry the token elsewhere: refused.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint:  endpoint,
		namespace: c.Namespace,
		tokenFile: cmp.Or(c.TokenFile, defaultTokenFile),
	}, nil
}

// Read implements Source: the peak and mean activity and the peak memory of
// every device the exporter reports in the window. A device without both
// activity series has no reading (unknown).
func (p *Prometheus) Read(ctx context.Context, window time.Duration) (map[Device]Reading, error) {
	raw, err := os.ReadFile(p.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read the token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, fmt.Errorf("the token file %s is empty", p.tokenFile)
	}
	// One evaluation time for the five queries: the poll's.
	now := time.Now()
	var values [5]map[Device]float64
	profiles := map[Device]map[string]bool{}
	errs := map[string]map[Device]float64{}
	for i, q := range queries(p.namespace, window) {
		if values[i], err = p.query(ctx, token, q, now, profiles, errs); err != nil {
			return nil, err
		}
	}
	return toReadings(values[0], values[1], values[2], values[3], values[4], errs, profiles, now), nil
}

// queries are the peak activity, the mean activity (both percent: the
// engine activity ratio times 100, or else the GPU utilisation) and the
// peak framebuffer used (MiB), one value per card, GPU instance and MIG
// profile, then the mean power draw (W) and the highest temperature (°C),
// one value per card, over the window widened by scrapeSlack. Each query
// reads the dcgm-exporter 4.9 name first: the or adds a device (or card) of
// the older name only when the newer one has no series for it, so one is
// never read twice; bytes are turned into MiB. A series the
// exporter does not give answers an empty vector: no value, not an error.
// The last query also carries the card's error series, as they stand at the
// evaluation time: over a range, a code replaced by another would still show,
// as the exporter puts the code in a label too. Of several series of a card
// (MIG instances, two pods of the exporter in a rollout) the highest value is
// read, never a sum. An or ignores metric names when it compares series, so
// the name is copied into labelSeries: without it a card's temperature would
// hide its errors. Only the namespace, validated as a DNS label, and the range in seconds
// enter them.
func queries(namespace string, window time.Duration) [5]string {
	secs := max(int64((window+time.Second-1)/time.Second), 1) + int64(scrapeSlack/time.Second)
	series := func(fn, metric, scale string) string {
		return fmt.Sprintf("max by (%s, %s, %s) (%s(%s{namespace=%q}[%ds])%s)",
			labelUUID, labelInstance, labelProfile, fn, metric, namespace, secs, scale)
	}
	card := func(fn, metric string) string {
		return fmt.Sprintf("max by (%s) (%s(%s{namespace=%q}[%ds]))", labelUUID, fn, metric, namespace, secs)
	}
	activity := func(fn string) string {
		return series(fn, metricEngineRatio, " * 100") + " or " + series(fn, metricEngineActive, " * 100") +
			" or " + series(fn, metricGPUUtil, "")
	}
	memory := series("max_over_time", metricFBUsedBytes, " / 1048576") + " or " + series("max_over_time", metricFBUsed, "")
	errs := fmt.Sprintf(`label_replace(max by (%s, __name__) ({__name__=~"%s|%s|%s",namespace=%q}), %q, "$1", "__name__", "(.+)")`,
		labelUUID, metricXid, metricXidOld, metricECC, namespace, labelSeries)
	return [5]string{activity("max_over_time"), activity("avg_over_time"), memory,
		card("avg_over_time", metricPowerWatts) + " or " + card("avg_over_time", metricPower),
		card("max_over_time", metricTempCelsius) + " or " + card("max_over_time", metricTemp) + " or " + errs}
}

// query runs one instant query at the time at and returns its value per
// device, adding the MIG profiles it names to profiles and the error series
// to errs.
func (p *Prometheus) query(ctx context.Context, token, query string, at time.Time,
	profiles map[Device]map[string]bool, errs map[string]map[Device]float64) (map[Device]float64, error) {
	body, err := p.queryBody(ctx, token, query, at)
	if err != nil {
		return nil, err
	}
	return parseVector(body, profiles, errs)
}

func (p *Prometheus) queryBody(ctx context.Context, token, query string, at time.Time) ([]byte, error) {
	u := *p.endpoint
	u.RawQuery = url.Values{
		"query": {query},
		// The parameter the tenancy port checks the token against.
		"namespace": {p.namespace},
		"time":      {strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', 3, 64)},
		// A store that does not answer fails the query rather than
		// leaving out its samples (Thanos); warnings are refused below.
		"partial_response": {"false"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build the query: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query the activity source: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("the answer is over %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("the activity source answered %s: %q", resp.Status, truncate(body, 256))
	}
	return body, nil
}

// vector is the answer of an instant query.
type vector struct {
	Status   string   `json:"status"`
	Error    string   `json:"error"`
	Warnings []string `json:"warnings"`
	Data     struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []json.RawMessage `json:"value"` // [time, "value"]
		} `json:"result"`
	} `json:"data"`
}

// parseVector reads an instant vector: the value of each series by its UUID
// and GPU_I_ID labels, and its GPU_I_PROFILE into profiles. An answer with
// warnings (a partial answer) is an error. A series without a UUID is left
// out (it must never read as the zero Device), and so is a value that is not
// finite; of two series of one device, the higher counts. A series named in
// labelSeries is a card's error series: it goes to errs under that name.
func parseVector(body []byte, profiles map[Device]map[string]bool, errs map[string]map[Device]float64) (map[Device]float64, error) {
	var v vector
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("decode the answer: %w", err)
	}
	if v.Status != "success" {
		return nil, fmt.Errorf("the activity source answered status %q: %q", v.Status, truncate([]byte(v.Error), 256))
	}
	if len(v.Warnings) > 0 {
		return nil, fmt.Errorf("the activity source answered with %d warnings (a partial answer): %q", len(v.Warnings), truncate([]byte(v.Warnings[0]), 256))
	}
	if v.Data.ResultType != "vector" {
		return nil, fmt.Errorf("the activity source answered a %q, want a vector", v.Data.ResultType)
	}
	out := make(map[Device]float64, len(v.Data.Result))
	for _, s := range v.Data.Result {
		var text string
		if len(s.Value) != 2 || json.Unmarshal(s.Value[1], &text) != nil {
			return nil, errors.New("the activity source answered a sample that is not [time, \"value\"]")
		}
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, fmt.Errorf("the activity source answered the value %q: %w", truncate([]byte(text), 64), err)
		}
		d := Device{UUID: s.Metric[labelUUID], Instance: s.Metric[labelInstance]}
		if d.UUID == "" || !finite(f) {
			continue
		}
		into := out
		if name := s.Metric[labelSeries]; name != "" {
			if errs[name] == nil {
				errs[name] = map[Device]float64{}
			}
			into = errs[name]
		} else {
			addProfile(profiles, d, s.Metric[labelProfile])
		}
		if old, seen := into[d]; !seen || f > old {
			into[d] = f
		}
	}
	return out, nil
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}
