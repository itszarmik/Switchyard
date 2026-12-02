package secrets

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Results, the result label of the KMS and resolution metrics.
const (
	resultOK      = "ok"
	resultError   = "error"
	resultTimeout = "timeout"
)

// Resolution results, the result label of
// switchyard_credential_resolutions_total.
const (
	// ResolveHit is a credential served from the cache.
	ResolveHit = "hit"
	// ResolveDecrypted is a credential decrypted through the KMS.
	ResolveDecrypted = "decrypted"
	// ResolveStale is a cached credential served past its TTL because the
	// KMS failed.
	ResolveStale = "stale"
	// ResolveFailed is a credential that could not be decrypted: the KMS
	// failed, or the ciphertext does not open.
	ResolveFailed = "failed"
	// ResolveNegative is a request refused from the negative cache, while
	// a recent failure is remembered.
	ResolveNegative = "negative"
)

// Metrics are the KMS's and the CredentialResolver's metrics. A nil
// *Metrics records nothing.
type Metrics struct {
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	resolutions *prometheus.CounterVec
	cached      prometheus.Gauge
	// byResult holds the resolutions' counters, looked up once, so that
	// counting a cache hit allocates nothing.
	byResult map[string]prometheus.Counter
}

// NewMetrics registers switchyard_kms_requests_total{backend,op,result},
// switchyard_kms_request_duration_seconds{backend,op},
// switchyard_credential_resolutions_total{result} and
// switchyard_credential_cache_entries on reg (nil registers nothing).
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "switchyard_kms_requests_total",
			Help: "Calls to the KMS of tenant credentials, by backend (local, vault, aws or gcp), operation (wrap, unwrap or token) and result (ok, error or timeout).",
		}, []string{"backend", "op", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "switchyard_kms_request_duration_seconds",
			Help:    "Duration of calls to the KMS of tenant credentials, by backend and operation.",
			Buckets: []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"backend", "op"}),
		resolutions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "switchyard_credential_resolutions_total",
			Help: "Tenant credentials looked up for requests, by result: hit (cached), decrypted (through the KMS), stale (cached, served past its TTL while the KMS fails), failed (could not be decrypted) or negative (a recent failure remembered).",
		}, []string{"result"}),
		cached: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "switchyard_credential_cache_entries",
			Help: "Decrypted tenant credentials this replica holds in memory.",
		}),
	}
	m.byResult = make(map[string]prometheus.Counter, 5)
	for _, r := range []string{ResolveHit, ResolveDecrypted, ResolveStale, ResolveFailed, ResolveNegative} {
		m.byResult[r] = m.resolutions.WithLabelValues(r)
	}
	if reg == nil {
		return m, nil
	}
	for _, c := range []prometheus.Collector{m.requests, m.duration, m.resolutions, m.cached} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("secrets: register metrics: %w", err)
		}
	}
	return m, nil
}

// request records a KMS call.
func (m *Metrics) request(backend, op string, err error, d time.Duration) {
	if m == nil {
		return
	}
	result := resultOK
	if err != nil {
		result = resultError
		var e *Error
		if errors.As(err, &e) && e.Timeout {
			result = resultTimeout
		}
	}
	m.requests.WithLabelValues(backend, op, result).Inc()
	m.duration.WithLabelValues(backend, op).Observe(d.Seconds())
}

// resolution counts a resolution.
func (m *Metrics) resolution(result string) {
	if m != nil {
		m.byResult[result].Inc()
	}
}

// cacheSize sets the cache's size.
func (m *Metrics) cacheSize(n int) {
	if m != nil {
		m.cached.Set(float64(n))
	}
}
