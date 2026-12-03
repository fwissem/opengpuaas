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
	// TokenFile is the pod's projected ServiceAccount token.
	TokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: the path of the pod's token file, not a credential
)

const (
	// maxResponseBytes bounds one answer of the querier.
	maxResponseBytes = 16 << 20
	// requestTimeout bounds one query when the caller's context does not;
	// the poller bounds the whole poll to the same.
	requestTimeout = 20 * time.Second
)

// PrometheusConfig is where and how the Prometheus source reads.
type PrometheusConfig struct {
	// URL is the querier: https, or http on a loopback host.
	URL string
	// Namespace is the DCGM exporter's namespace, a DNS label: the constant
	// label filter of every query.
	Namespace string
	// CAFile holds the PEM certificates that may sign the querier's
	// certificate (https only). Empty: ServiceCAFile.
	CAFile string
	// TokenFile holds the bearer token, read at every Read. Empty: TokenFile.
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

func parseTarget(rawURL, namespace string) (*url.URL, error) {
	if msgs := validation.IsDNS1123Label(namespace); len(msgs) > 0 {
		return nil, fmt.Errorf("activity namespace %q: %s", namespace, strings.Join(msgs, "; "))
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("activity url: %w", err)
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	switch {
	case u.Scheme != "https" && (u.Scheme != "http" || !loopback):
		return nil, fmt.Errorf("activity url %q: want https (http only on a loopback host)", rawURL)
	case host == "":
		return nil, fmt.Errorf("activity url %q has no host", rawURL)
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, fmt.Errorf("activity url %q: want no credentials, query or fragment", rawURL)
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
			return nil, fmt.Errorf("activity CA: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("activity CA %s holds no PEM certificate", caFile)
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
		tokenFile: cmp.Or(c.TokenFile, TokenFile),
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
	var values [3]map[Device]float64
	for i, q := range queries(p.namespace, window) {
		if values[i], err = p.query(ctx, token, q); err != nil {
			return nil, err
		}
	}
	return toReadings(values[0], values[1], values[2], time.Now()), nil
}

// queries are the peak activity, the mean activity (both percent: the
// engine activity ratio times 100, or else the GPU utilisation) and the
// peak framebuffer used (MiB), one value per card and GPU instance. Only the
// namespace, validated as a DNS label, and the window enter them.
func queries(namespace string, window time.Duration) [3]string {
	secs := max(int64((window+time.Second-1)/time.Second), 1)
	series := func(fn, metric, scale string) string {
		return fmt.Sprintf("max by (%s, %s) (%s(%s{namespace=%q}[%ds])%s)", labelUUID, labelInstance, fn, metric, namespace, secs, scale)
	}
	activity := func(fn string) string {
		return series(fn, metricEngineActive, " * 100") + " or " + series(fn, metricGPUUtil, "")
	}
	return [3]string{activity("max_over_time"), activity("avg_over_time"), series("max_over_time", metricFBUsed, "")}
}

// query runs one instant query and returns its value per device.
func (p *Prometheus) query(ctx context.Context, token, query string) (map[Device]float64, error) {
	u := *p.endpoint
	// namespace is the parameter the tenancy port checks the token against.
	u.RawQuery = url.Values{"query": {query}, "namespace": {p.namespace}}.Encode()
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
	return parseVector(body)
}

// vector is the answer of an instant query.
type vector struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []json.RawMessage `json:"value"` // [time, "value"]
		} `json:"result"`
	} `json:"data"`
}

// parseVector reads an instant vector: the value of each series by its UUID
// and GPU_I_ID labels. A series without a UUID is left out (it must never
// read as the zero Device); of two series of one device, the higher counts.
func parseVector(body []byte) (map[Device]float64, error) {
	var v vector
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("decode the answer: %w", err)
	}
	if v.Status != "success" {
		return nil, fmt.Errorf("the activity source answered status %q: %q", v.Status, truncate([]byte(v.Error), 256))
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
		if old, seen := out[d]; d.UUID != "" && (!seen || f > old) {
			out[d] = f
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
