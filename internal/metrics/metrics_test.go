package metrics

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("scrape: %d", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	return string(body)
}

func TestMetrics(t *testing.T) {
	m := New("1.2.3", func(context.Context) (Counts, error) {
		return Counts{Packages: 7, UpstreamBytes: 4096, UpstreamArchive: 3}, nil
	})
	m.Request("GET", "GET /api/packages/{package}", 200, 20*time.Millisecond)
	m.Request("GET", "GET /api/packages/{package}", 200, 30*time.Millisecond)
	m.Request("BREW", "/", 404, time.Millisecond)
	m.InFlight(1)
	m.RateLimited()
	m.Published()
	m.Download(SourceUpstream)
	m.Webhook("delivered")

	out := scrape(t, m)
	for _, want := range []string{
		`pubpkg_build_info{version="1.2.3"} 1`,
		`pubpkg_http_requests_total{code="200",method="GET",route="GET /api/packages/{package}"} 2`,
		`pubpkg_http_requests_total{code="404",method="other",route="/"} 1`,
		`pubpkg_http_request_duration_seconds_count{method="GET",route="GET /api/packages/{package}"} 2`,
		`pubpkg_http_requests_in_flight 1`,
		`pubpkg_http_rate_limited_total 1`,
		`pubpkg_versions_published_total 1`,
		`pubpkg_archive_downloads_total{source="hosted"} 0`,
		`pubpkg_archive_downloads_total{source="upstream"} 1`,
		`pubpkg_webhook_deliveries_total{result="delivered"} 1`,
		`pubpkg_webhook_deliveries_total{result="failed"} 0`,
		`pubpkg_packages 7`,
		`pubpkg_upstream_cache_bytes 4096`,
		`pubpkg_upstream_cache_archives 3`,
		`go_goroutines`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the scrape lacks %s", want)
		}
	}
}

func TestStoreErrorLeavesGaugesOut(t *testing.T) {
	m := New("dev", func(context.Context) (Counts, error) { return Counts{}, errors.New("database is away") })
	out := scrape(t, m)
	if strings.Contains(out, "pubpkg_packages") || !strings.Contains(out, "pubpkg_build_info") {
		t.Errorf("scrape with a failing store:\n%s", out)
	}
}

func TestNilRecordsNothing(t *testing.T) {
	var m *Metrics
	m.Request("GET", "/", 200, time.Second)
	m.InFlight(1)
	m.RateLimited()
	m.Published()
	m.Download(SourceHosted)
	m.Webhook("failed")
}
