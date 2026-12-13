package imagecache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedCacheLogs struct {
	mu         sync.Mutex
	info, warn []string
}

func (l *capturedCacheLogs) infof(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info = append(l.info, fmt.Sprintf(format, args...))
}

func (l *capturedCacheLogs) warnf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warn = append(l.warn, fmt.Sprintf(format, args...))
}

func (l *capturedCacheLogs) read() (string, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.info, "\n"), strings.Join(l.warn, "\n")
}

func (l *capturedCacheLogs) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info, l.warn = nil, nil
}

func newObservedManager(t *testing.T) (*Manager, Config, *capturedCacheLogs) {
	t.Helper()
	dir := t.TempDir()
	ca := newAuthority(t, false)
	cfg := Config{Enabled: true, Directory: filepath.Join(dir, "images"), TTL: "24h",
		CACertFile: filepath.Join(dir, "ca.crt"), CAKeyFile: filepath.Join(dir, "ca.key"),
		MaxFileSize: 1 << 20, StatsInterval: "1h", LogRequests: true}
	if err := os.WriteFile(cfg.CACertFile, ca.cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CAKeyFile, ca.key, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cache.yaml")
	writeConfig(t, path, cfg)
	logs := &capturedCacheLogs{}
	m := New(path, logs.infof, logs.warnf)
	t.Cleanup(func() { m.Close() })
	if m.active() == nil {
		t.Fatal("cache did not initialize")
	}
	logs.reset()
	return m, cfg, logs
}

func TestObservabilityHitMissBytesAndBypasses(t *testing.T) {
	m, _, logs := newObservedManager(t)
	const body = "complete image"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse(body), nil
	})}
	readResponse(t, rt, blobRequest("a.metrics", "first"))
	partial, err := rt.RoundTrip(blobRequest("a.metrics", "second"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.ReadFull(partial.Body, make([]byte, 2)); err != nil || n != 2 {
		t.Fatalf("partial cache read: %d %v", n, err)
	}
	partial.Body.Close()
	readResponse(t, rt, blobRequest("a.metrics", "third"))
	ranged := blobRequest("a.metrics", "range")
	ranged.Header.Set("Range", "bytes=0-1")
	readResponse(t, rt, ranged)
	expired := blobRequest("a.metrics", "expired")
	expired.URL.RawQuery = "sig=secret&exp=1&data=opaque"
	readResponse(t, rt, expired)
	got := m.stats.snapshot()
	c := got.Counters
	if c.Hits != 3 || c.Misses != 1 || c.BypassRequests != 1 || got.CacheLookups != 4 || got.HitRate != 3.0/4.0 {
		t.Fatalf("incorrect request classification: %+v", got)
	}
	if c.CacheWrites != 1 || c.UpstreamRequests != 2 || c.CachedResponseBytes != uint64(2+2*len(body)) ||
		c.UpstreamResponseBytes != uint64(2*len(body)) || c.IncompleteDownloads != 0 {
		t.Fatalf("incorrect storage/byte counters: %+v", c)
	}
	info, warn := logs.read()
	for _, event := range []string{"event=miss", "event=hit", "event=store", "reason=request_range"} {
		if !strings.Contains(info, event) {
			t.Fatalf("missing %s from logs: %s", event, info)
		}
	}
	if warn != "" {
		t.Fatal(warn)
	}
}

func TestObservabilityErrorsStayVisibleWithoutSignedURLs(t *testing.T) {
	m, cfg, logs := newObservedManager(t)
	const secret = "private-signature-do-not-log"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: errors.New("upstream unavailable")}
	})}
	for _, enabled := range []bool{true, false} {
		cfg.LogRequests = enabled
		writeConfig(t, m.path, cfg)
		m.reload()
		logs.reset()
		if _, err := rt.RoundTrip(blobRequest("a.error", secret)); err == nil {
			t.Fatal("upstream error was swallowed")
		}
		info, warn := logs.read()
		if strings.Contains(info+warn, secret) || strings.Contains(info+warn, "?sig=") || strings.Contains(info+warn, "data=") {
			t.Fatalf("signed URL leaked into logs: %s %s", info, warn)
		}
		if !strings.Contains(warn, "event=upstream_error") || !strings.Contains(warn, "reason=io_error") {
			t.Fatalf("warning suppressed: %s", warn)
		}
		if !enabled && info != "" {
			t.Fatalf("logRequests=false emitted request logs: %s", info)
		}
	}
	got := m.stats.snapshot().Counters
	if got.Misses != 2 || got.UpstreamErrors != 2 || got.UpstreamRequests != 2 {
		t.Fatalf("error counters: %+v", got)
	}
}

type failingImageReader struct{ err error }

func (r failingImageReader) Read([]byte) (int, error) { return 0, r.err }

func TestObservabilityCountsAllUpstreamBodyReadErrors(t *testing.T) {
	for _, kind := range []string{"cacheable", "request_bypass", "response_bypass"} {
		t.Run(kind, func(t *testing.T) {
			m, _, logs := newObservedManager(t)
			const secret = "body-signature-do-not-log"
			rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp := imageResponse("placeholder")
				resp.ContentLength = 32
				resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("partial"), failingImageReader{&url.Error{Op: "read", URL: r.URL.String(), Err: io.ErrUnexpectedEOF}}))
				if kind == "response_bypass" {
					resp.StatusCode = http.StatusForbidden
				}
				return resp, nil
			})}
			r := blobRequest("a.body_error", secret)
			if kind == "request_bypass" {
				r.Header.Set("Range", "bytes=0-31")
			}
			resp, err := rt.RoundTrip(r)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(resp.Body); err == nil {
				t.Fatal("expected upstream body failure")
			}
			resp.Body.Read(make([]byte, 1)) // Repeated errors must count only once.
			resp.Body.Close()
			got := m.stats.snapshot().Counters
			if got.UpstreamReadErrors != 1 || got.UpstreamErrors != 0 || got.UpstreamResponseBytes != uint64(len("partial")) ||
				got.CacheWrites != 0 || got.CacheWriteErrors != 0 {
				t.Fatalf("body error counters: %+v", got)
			}
			if (kind == "cacheable" && got.IncompleteDownloads != 1) || (kind != "cacheable" && got.IncompleteDownloads != 0) {
				t.Fatalf("incomplete cache capture count: %+v", got)
			}
			info, warn := logs.read()
			if strings.Count(warn, "event=upstream_read_error") != 1 || strings.Contains(info+warn, secret) {
				t.Fatalf("unsafe or repeated body failure log: %s %s", info, warn)
			}
		})
	}
}

func TestObservabilityCountsConcurrentDuplicatePublication(t *testing.T) {
	m, _, _ := newObservedManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse("same image"), nil
	})}
	// Both downloads start before either body finishes. Only publication is
	// shared, so there must be two misses and exactly one successful write.
	responses := make([]*http.Response, 2)
	for i := range responses {
		var err error
		responses[i], err = rt.RoundTrip(blobRequest("a.duplicate_metrics", fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for _, response := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer response.Body.Close()
			if _, err := io.ReadAll(response.Body); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	waitForWrites(t, m)
	got := m.stats.snapshot().Counters
	if got.Misses != 2 || got.Hits != 0 || got.UpstreamRequests != 2 || got.CacheWrites != 1 || got.DuplicateWritesSkipped != 1 || got.CacheWriteErrors != 0 {
		t.Fatalf("duplicate publication counters: %+v", got)
	}
}

type statsFileSnapshot struct {
	statsSnapshot
	Active        bool   `json:"active"`
	BypassReason  string `json:"bypass_reason"`
	IndexedFiles  int    `json:"indexed_files"`
	MemoryLimit   int64  `json:"memory_limit_bytes"`
	BufferedBytes int64  `json:"buffered_bytes"`
	PendingWrites int    `json:"pending_writes"`
}

func loadStatsSnapshot(t *testing.T, directory string) statsFileSnapshot {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, "stats.json"))
	if err != nil {
		t.Fatal(err)
	}
	var result statsFileSnapshot
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestObservabilityStatsRefreshAndHotReload(t *testing.T) {
	m, cfg, logs := newObservedManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse("image"), nil
	})}
	readResponse(t, rt, blobRequest("a.refresh", "first"))
	readResponse(t, rt, blobRequest("a.refresh", "second"))
	if initial := loadStatsSnapshot(t, cfg.Directory); initial.CacheLookups != 0 {
		t.Fatal("requests synchronously rewrote the stats file")
	}
	cfg.StatsInterval, cfg.LogRequests = "1s", false
	writeConfig(t, m.path, cfg)
	deadline := time.Now().Add(6 * time.Second)
	for {
		got := loadStatsSnapshot(t, cfg.Directory)
		if m.state.Load().statsInterval == time.Second && !m.state.Load().config.LogRequests && got.CacheLookups == 2 {
			if got.Counters.Hits != 1 || got.Counters.Misses != 1 || got.HitRate != 0.5 || !got.Active || got.IndexedFiles != 1 {
				t.Fatalf("bad refreshed snapshot: %+v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stats interval/logRequests did not hot-reload and flush")
		}
		time.Sleep(20 * time.Millisecond)
	}
	logs.reset()
	readResponse(t, rt, blobRequest("a.refresh", "third"))
	if info, _ := logs.read(); info != "" {
		t.Fatalf("hot-loaded logRequests=false still logs requests: %s", info)
	}
	m.Close()
	final := loadStatsSnapshot(t, cfg.Directory)
	if final.Counters.Hits != 2 || final.Active || final.BypassReason != "stopped" {
		t.Fatalf("shutdown did not flush final counters/status: %+v", final)
	}
}

func TestObservabilityStatsWriteFailureDoesNotAffectImages(t *testing.T) {
	m, cfg, logs := newObservedManager(t)
	path := filepath.Join(cfg.Directory, "stats.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	m.flushStats()
	m.flushStats()
	_, warn := logs.read()
	if strings.Count(warn, "event=stats_write_failed") != 1 {
		t.Fatalf("identical stats failures should log once: %s", warn)
	}
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse("usable image"), nil
	})}
	for range 2 {
		if got := readResponse(t, rt, blobRequest("a.stats_failure", "valid")); got != "usable image" {
			t.Fatal(got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m.flushStats()
	if got := loadStatsSnapshot(t, cfg.Directory); got.Counters.Hits != 1 || got.Counters.CacheWrites != 1 {
		t.Fatalf("stats failure interrupted request counters: %+v", got)
	}
	if info, _ := logs.read(); !strings.Contains(info, "event=stats_write_recovered") {
		t.Fatal("stats recovery not logged")
	}
}

func TestObservabilityConfigDefaultsAndInvalidIntervals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.yaml")
	if err := os.WriteFile(path, []byte("enabled: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := readConfig(path)
	if err != nil || cfg.StatsInterval != "5s" || !cfg.LogRequests || !cfg.ShareUpstreamConnections {
		t.Fatalf("observability defaults: %+v %v", cfg, err)
	}
	for _, interval := range []string{"0s", "500ms", "-1s", "invalid"} {
		if err := os.WriteFile(path, []byte("statsInterval: "+interval+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readConfig(path); err == nil {
			t.Fatalf("accepted invalid stats interval %s", interval)
		}
	}
}
