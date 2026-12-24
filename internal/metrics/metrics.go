// Package metrics exposes what the server does in the Prometheus format.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the server's instruments. Every method is safe to call on a
// nil *Metrics, which records nothing; that is what a server without a
// metrics listener has.
type Metrics struct {
	registry *prometheus.Registry

	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	inFlight    prometheus.Gauge
	rateLimited prometheus.Counter
	published   prometheus.Counter
	downloads   *prometheus.CounterVec
	webhooks    *prometheus.CounterVec
}

// Counts is what the gauges of stored things are read from, at each scrape.
type Counts struct {
	Packages        int
	UpstreamBytes   int64
	UpstreamArchive int
}

// New returns the instruments, registered together with the usual Go and
// process collectors. version labels the build. counts, if not nil, is
// called at each scrape; an error leaves its gauges out of that scrape.
func New(version string, counts func(ctx context.Context) (Counts, error)) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pubpkg_http_requests_total",
			Help: "HTTP requests answered, by method, route and status code.",
		}, []string{"method", "route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "pubpkg_http_request_duration_seconds",
			Help:    "Time to answer an HTTP request, by method and route.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 120},
		}, []string{"method", "route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "pubpkg_http_requests_in_flight",
			Help: "HTTP requests being answered right now.",
		}),
		rateLimited: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pubpkg_http_rate_limited_total",
			Help: "HTTP requests refused because their client made too many.",
		}),
		published: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pubpkg_versions_published_total",
			Help: "Package versions published since the server started.",
		}),
		downloads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pubpkg_archive_downloads_total",
			Help: "Archives served, by source: hosted here or fetched from upstream.",
		}, []string{"source"}),
		webhooks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pubpkg_webhook_deliveries_total",
			Help: "Event webhook deliveries, by result: delivered, failed or dropped.",
		}, []string{"result"}),
	}
	info := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pubpkg_build_info",
		Help: "The running version; the value is always 1.",
	}, []string{"version"})
	info.WithLabelValues(version).Set(1)
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		info, m.requests, m.duration, m.inFlight, m.rateLimited, m.published, m.downloads, m.webhooks,
	)
	// Make the series exist from the start, so that a rate over them is
	// zero instead of absent.
	for _, source := range []string{SourceHosted, SourceUpstream} {
		m.downloads.WithLabelValues(source)
	}
	for _, result := range []string{"delivered", "failed", "dropped"} {
		m.webhooks.WithLabelValues(result)
	}
	if counts != nil {
		m.registry.MustRegister(&stored{counts: counts})
	}
	return m
}

// Sources of a download.
const (
	SourceHosted   = "hosted"
	SourceUpstream = "upstream"
)

// Handler serves the metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Request records one answered request. route is the pattern that matched,
// never the path, which would make a series per package.
func (m *Metrics) Request(method, route string, code int, took time.Duration) {
	if m == nil {
		return
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		method = "other" // whatever a client makes up must not become a label
	}
	m.requests.WithLabelValues(method, route, strconv.Itoa(code)).Inc()
	m.duration.WithLabelValues(method, route).Observe(took.Seconds())
}

// InFlight changes the number of requests being answered by delta.
func (m *Metrics) InFlight(delta float64) {
	if m != nil {
		m.inFlight.Add(delta)
	}
}

// RateLimited records a request refused by the rate limit.
func (m *Metrics) RateLimited() {
	if m != nil {
		m.rateLimited.Inc()
	}
}

// Published records a published version.
func (m *Metrics) Published() {
	if m != nil {
		m.published.Inc()
	}
}

// Download records an archive served from source.
func (m *Metrics) Download(source string) {
	if m != nil {
		m.downloads.WithLabelValues(source).Inc()
	}
}

// Webhook records the end of a webhook delivery.
func (m *Metrics) Webhook(result string) {
	if m != nil {
		m.webhooks.WithLabelValues(result).Inc()
	}
}

// stored reads the gauges of stored things when scraped.
type stored struct {
	counts func(ctx context.Context) (Counts, error)
}

var (
	packagesDesc = prometheus.NewDesc("pubpkg_packages", "Packages hosted here.", nil, nil)
	cacheBytes   = prometheus.NewDesc("pubpkg_upstream_cache_bytes", "Size of the archives cached from upstream.", nil, nil)
	cacheCount   = prometheus.NewDesc("pubpkg_upstream_cache_archives", "Archives cached from upstream.", nil, nil)
)

func (s *stored) Describe(ch chan<- *prometheus.Desc) {
	ch <- packagesDesc
	ch <- cacheBytes
	ch <- cacheCount
}

func (s *stored) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := s.counts(ctx)
	if err != nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(packagesDesc, prometheus.GaugeValue, float64(c.Packages))
	ch <- prometheus.MustNewConstMetric(cacheBytes, prometheus.GaugeValue, float64(c.UpstreamBytes))
	ch <- prometheus.MustNewConstMetric(cacheCount, prometheus.GaugeValue, float64(c.UpstreamArchive))
}
