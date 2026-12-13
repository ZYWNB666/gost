package imagecache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	xmetrics "github.com/go-gost/x/metrics"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
)

type cacheMetricSample struct {
	typ   dto.MetricType
	value float64
	sum   float64
}

func gatherCacheMetrics(t *testing.T, path string) map[string]cacheMetricSample {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	families, err := xmetrics.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]cacheMetricSample)
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "gost_image_cache_") {
			continue
		}
		for _, sample := range family.Metric {
			name := family.GetName()
			if family.GetType() == dto.MetricType_HISTOGRAM {
				if name != "gost_image_cache_response_duration_seconds" || len(sample.Label) != 2 || sample.Label[1].GetName() != "result" {
					t.Fatalf("unexpected histogram: %s %v", name, sample.Label)
				}
				result := sample.Label[1].GetValue()
				if result != "hit" && result != "miss" {
					t.Fatalf("unexpected histogram result %q", result)
				}
				name += "_" + result
			} else if len(sample.Label) != 1 {
				t.Fatalf("unexpected labels: %s %v", name, sample.Label)
			}
			if sample.Label[0].GetName() != "cache" {
				t.Fatalf("unexpected cache metric labels: %s %v", family.GetName(), sample.Label)
			}
			if sample.Label[0].GetValue() != absolute {
				continue
			}
			if _, exists := out[name]; exists {
				t.Fatalf("duplicate series for shared cache: %s", name)
			}
			value := cacheMetricSample{typ: family.GetType()}
			switch value.typ {
			case dto.MetricType_COUNTER:
				value.value = sample.GetCounter().GetValue()
			case dto.MetricType_GAUGE:
				value.value = sample.GetGauge().GetValue()
			case dto.MetricType_HISTOGRAM:
				value.value = float64(sample.GetHistogram().GetSampleCount())
				value.sum = sample.GetHistogram().GetSampleSum()
			default:
				t.Fatalf("unexpected metric type: %s %v", family.GetName(), value.typ)
			}
			out[name] = value
		}
	}
	return out
}

func requireCacheMetric(t *testing.T, got map[string]cacheMetricSample, suffix string, typ dto.MetricType, value float64) {
	t.Helper()
	name := "gost_image_cache_" + suffix
	if sample, ok := got[name]; !ok || sample.typ != typ || sample.value != value {
		t.Fatalf("%s: got %+v present=%t, want type=%v value=%g", name, sample, ok, typ, value)
	}
}

func TestCacheMetricsExposeLiveCountersWithoutStatsFile(t *testing.T) {
	m, cfg, _ := newObservedManager(t)
	const id, secret, body = "a.metric-private-id", "signed-query-secret", "complete image"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "offline") {
			return nil, errors.New("offline")
		}
		resp := imageResponse(body)
		if strings.HasSuffix(r.URL.Path, "forbidden") {
			resp.StatusCode = http.StatusForbidden
		}
		return resp, nil
	})}
	readResponse(t, rt, blobRequest(id, secret))
	readResponse(t, rt, blobRequest(id, secret))
	rangeRequest := blobRequest(id, secret)
	rangeRequest.Header.Set("Range", "bytes=0-1")
	readResponse(t, rt, rangeRequest)
	readResponse(t, rt, blobRequest("a.forbidden", secret))
	if _, err := rt.RoundTrip(blobRequest("a.offline", secret)); err == nil {
		t.Fatal("expected upstream error")
	}
	// Make the snapshot unreadable as a JSON file; collection must use memory.
	statsPath := filepath.Join(cfg.Directory, "stats.json")
	if err := os.Remove(statsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(statsPath, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(statsPath)
	got := gatherCacheMetrics(t, m.path)
	for suffix, value := range map[string]float64{
		"hits_total": 1, "misses_total": 3, "lookups_total": 4,
		"bypass_requests_total": 1, "upstream_requests_total": 4, "upstream_errors_total": 1,
		"cache_queued_total": 1, "cache_writes_total": 1, "response_not_cacheable_total": 1,
		"cached_response_bytes_total": float64(len(body)), "upstream_response_bytes_total": 3 * float64(len(body)),
	} {
		requireCacheMetric(t, got, suffix, dto.MetricType_COUNTER, value)
	}
	// All existing JSON counters are part of the exported metric contract.
	data, err := json.Marshal(m.stats.snapshot().Counters)
	if err != nil {
		t.Fatal(err)
	}
	var counters map[string]float64
	if err := json.Unmarshal(data, &counters); err != nil {
		t.Fatal(err)
	}
	for name, value := range counters {
		requireCacheMetric(t, got, name+"_total", dto.MetricType_COUNTER, value)
	}
	for suffix, value := range map[string]float64{
		"enabled": 1, "active": 1, "indexed_files": 1, "hit_ratio": 0.25,
		"buffered_bytes": 0, "pending_writes": 0, "memory_limit_bytes": float64(defaultMaxMemorySize),
		"ttl_seconds": 24 * 3600, "max_file_size_bytes": float64(cfg.MaxFileSize),
	} {
		requireCacheMetric(t, got, suffix, dto.MetricType_GAUGE, value)
	}
	started := got["gost_image_cache_started_timestamp_seconds"]
	if started.typ != dto.MetricType_GAUGE || started.value < float64(time.Now().Add(-time.Minute).Unix()) || started.value > float64(time.Now().Unix()+1) {
		t.Fatalf("bad start timestamp: %+v", started)
	}
	w := httptest.NewRecorder()
	promhttp.HandlerFor(xmetrics.Registry(), promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	text := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(text, "# TYPE gost_image_cache_hits_total counter") || !strings.Contains(text, "go_goroutines") {
		t.Fatalf("bad metrics HTTP response: status=%d body=%s", w.Code, text)
	}
	if !strings.Contains(text, "gost_image_cache_response_duration_seconds_bucket{") {
		t.Fatal("response time histogram missing before first observation")
	}
	for _, private := range []string{id, secret, "?sig=", "data=opaque"} {
		if strings.Contains(text, private) {
			t.Fatalf("request information leaked into metrics: %s", private)
		}
	}
}

type testImageWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w testImageWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	time.Sleep(5 * time.Millisecond)
	return w.ResponseRecorder.Write(p)
}

func TestResponseDurationOnlyIncludesSuccessfulForwarding(t *testing.T) {
	m, _, _ := newObservedManager(t)
	const body = "full image"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := imageResponse(body)
		switch r.URL.Path {
		case "/blobs/a.canceled":
			return nil, fmt.Errorf("round trip: %w", context.Canceled)
		case "/blobs/a.timeout":
			return nil, context.DeadlineExceeded
		case "/blobs/a.forbidden":
			resp.StatusCode = http.StatusForbidden
		case "/blobs/a.short":
			resp.ContentLength++
		case "/blobs/a.chunked":
			resp.ContentLength = -1
			resp.Header.Set("Cache-Control", "no-store")
		case "/blobs/a.disconnect":
			// Force the last bytes and EOF to arrive in one Read, before Write fails.
			resp.Body = io.NopCloser(iotest.DataErrReader(strings.NewReader(body)))
		}
		return resp, nil
	})}
	proxy := &httputil.ReverseProxy{Transport: rt, Rewrite: func(*httputil.ProxyRequest) {},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }}
	for _, id := range []string{"a.canceled", "a.timeout", "a.forbidden", "a.short", "a.range"} {
		r := blobRequest(id, "valid")
		if id == "a.range" {
			r.Header.Set("Range", "bytes=0-1")
		}
		m.forwardResponse(httptest.NewRecorder(), r, proxy)
	}
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Fatalf("expected downstream write abort, got %v", p)
			}
		}()
		r := blobRequest("a.disconnect", "valid")
		ctx := context.WithValue(r.Context(), http.ServerContextKey, &http.Server{})
		m.forwardResponse(testImageWriter{httptest.NewRecorder(), io.ErrClosedPipe}, r.WithContext(ctx), proxy)
	}()
	got := gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, got, "response_duration_seconds_hit", dto.MetricType_HISTOGRAM, 0)
	requireCacheMetric(t, got, "response_duration_seconds_miss", dto.MetricType_HISTOGRAM, 0)
	requireCacheMetric(t, got, "upstream_errors_total", dto.MetricType_COUNTER, 2)
	requireCacheMetric(t, got, "upstream_canceled_total", dto.MetricType_COUNTER, 1)
	requireCacheMetric(t, got, "upstream_response_bytes_total", dto.MetricType_COUNTER, 4*float64(len(body)))

	// A complete cache miss counts even when storage is disallowed.
	m.forwardResponse(testImageWriter{httptest.NewRecorder(), nil}, blobRequest("a.chunked", "valid"), proxy)
	got = gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, got, "response_duration_seconds_miss", dto.MetricType_HISTOGRAM, 1)
	if got["gost_image_cache_response_duration_seconds_miss"].sum < 0.005 {
		t.Fatal("latency did not include the downstream write")
	}
}

func TestCacheMetricsHotReloadAndRegistrationLifecycle(t *testing.T) {
	m, cfg, _ := newObservedManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse("image"), nil })}
	proxy := &httputil.ReverseProxy{Transport: rt, Rewrite: func(*httputil.ProxyRequest) {}}
	for range 2 {
		m.forwardResponse(httptest.NewRecorder(), blobRequest("a.reload-metrics", "valid"), proxy)
		waitForWrites(t, m)
	}
	before := gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, before, "response_duration_seconds_hit", dto.MetricType_HISTOGRAM, 1)
	requireCacheMetric(t, before, "response_duration_seconds_miss", dto.MetricType_HISTOGRAM, 1)
	cfg.Enabled = false
	cfg.TTL = "2h"
	cfg.MaxMemorySize = 4 << 20
	cfg.MaxFileSize = 2 << 20
	writeConfig(t, m.path, cfg)
	m.reload()
	after := gatherCacheMetrics(t, m.path)
	for suffix, value := range map[string]float64{"enabled": 0, "active": 0, "ttl_seconds": 7200, "memory_limit_bytes": 4 << 20, "max_file_size_bytes": 2 << 20} {
		requireCacheMetric(t, after, suffix, dto.MetricType_GAUGE, value)
	}
	for name, sample := range before {
		if (sample.typ == dto.MetricType_COUNTER || sample.typ == dto.MetricType_HISTOGRAM) && after[name] != sample {
			t.Fatalf("hot reload reset counter %s: before=%+v after=%+v", name, sample, after[name])
		}
	}
	if before["gost_image_cache_started_timestamp_seconds"] != after["gost_image_cache_started_timestamp_seconds"] {
		t.Fatal("policy reload changed manager start timestamp")
	}
	m.Close()
	if got := gatherCacheMetrics(t, m.path); len(got) != 0 {
		t.Fatalf("closed manager still exported %d series", len(got))
	}
	restarted := New(m.path, nil, nil)
	defer restarted.Close()
	got := gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, got, "hits_total", dto.MetricType_COUNTER, 0)
	requireCacheMetric(t, got, "misses_total", dto.MetricType_COUNTER, 0)
	requireCacheMetric(t, got, "response_duration_seconds_hit", dto.MetricType_HISTOGRAM, 0)
	requireCacheMetric(t, got, "response_duration_seconds_miss", dto.MetricType_HISTOGRAM, 0)
	requireCacheMetric(t, got, "indexed_files", dto.MetricType_GAUGE, 1)
}

func TestCacheMetricsScrapeDoesNotWaitForDiskPublication(t *testing.T) {
	m, _, _ := newObservedManager(t)
	const body = "pending image"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse(body), nil })}
	store := m.state.Load().store
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() {
		proxy := &httputil.ReverseProxy{Transport: rt, Rewrite: func(*httputil.ProxyRequest) {}}
		m.forwardResponse(httptest.NewRecorder(), blobRequest("a.pending-metrics", "valid"), proxy)
		_, err := xmetrics.Registry().Gather()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("response or scrape waited for disk publication")
	}
	got := gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, got, "response_duration_seconds_miss", dto.MetricType_HISTOGRAM, 1)
	requireCacheMetric(t, got, "pending_writes", dto.MetricType_GAUGE, 1)
	requireCacheMetric(t, got, "buffered_bytes", dto.MetricType_GAUGE, float64(len(body)))
	requireCacheMetric(t, got, "indexed_files", dto.MetricType_GAUGE, 0)
	store.mu.Unlock()
	locked = false
	waitForWrites(t, m)
	got = gatherCacheMetrics(t, m.path)
	requireCacheMetric(t, got, "pending_writes", dto.MetricType_GAUGE, 0)
	requireCacheMetric(t, got, "buffered_bytes", dto.MetricType_GAUGE, 0)
	requireCacheMetric(t, got, "indexed_files", dto.MetricType_GAUGE, 1)
}

func TestCacheMetricsConcurrentRequestsScrapesAndClose(t *testing.T) {
	m, _, _ := newObservedManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse("image"), nil })}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			if _, err := xmetrics.Registry().Gather(); err != nil {
				done <- err
				return
			}
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var requests sync.WaitGroup
	for i := 0; i < 16; i++ {
		requests.Add(1)
		go func(i int) {
			defer requests.Done()
			r, err := rt.RoundTrip(blobRequest(fmt.Sprintf("a.concurrent-metric-%d", i), "valid"))
			if err != nil {
				t.Error(err)
				return
			}
			defer r.Body.Close()
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
		}(i)
	}
	requests.Wait()
	m.Close() // Collection may have taken a reference before unregistration.
	if got := gatherCacheMetrics(t, m.path); len(got) != 0 {
		t.Fatal("closed manager still registered")
	}
	restarted := New(m.path, nil, nil)
	defer restarted.Close()
	requireCacheMetric(t, gatherCacheMetrics(t, m.path), "misses_total", dto.MetricType_COUNTER, 0)
}
