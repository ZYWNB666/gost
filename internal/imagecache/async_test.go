package imagecache

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Hold publication as if a disk operation were stalled. A complete response
// must still arrive, and the next request must not see an unpublished image.
func TestAsyncResponseDoesNotWaitForPublication(t *testing.T) {
	m, _, _ := newTestManager(t)
	store := m.state.Load().store
	var calls atomic.Int32
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		label := r.URL.Query().Get("sig")
		resp := imageResponse(strings.Repeat(label, 40000))
		resp.Header.Set("ETag", label)
		return resp, nil
	})}
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	for _, label := range []string{"one", "two"} {
		got := readWhileWriterBlocked(t, rt, "k3.async.bg_cb", label)
		if got != strings.Repeat(label, 40000) {
			t.Fatal("forwarded response was corrupted")
		}
	}
	if len(store.index) != 0 || m.stats.snapshot().Counters.Hits != 0 {
		t.Fatal("unfinished data was published to the index")
	}
	used, pending := m.writer.usage()
	if used == 0 || pending != 2 {
		t.Fatalf("buffers were not retained for the writers: %d bytes, %d pending", used, pending)
	}
	store.mu.Unlock()
	locked = false
	waitForWrites(t, m)
	r, hit := store.lookup("k3.async.bg_cb", time.Hour, 1<<20)
	if !hit {
		t.Fatal("completed image was not indexed")
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	label := r.Header.Get("ETag")
	if err != nil || (label != "one" && label != "two") || string(body) != strings.Repeat(label, 40000) {
		t.Fatal("duplicate writers mixed image bytes and metadata")
	}
	readResponse(t, rt, blobRequest("k3.async.bg_cb", "later"))
	if calls.Load() != 2 {
		t.Fatal("published cache did not serve the next request")
	}
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("buffer quota leaked")
	}
}

func readWhileWriterBlocked(t *testing.T, rt http.RoundTripper, id, sig string) string {
	t.Helper()
	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := rt.RoundTrip(blobRequest(id, sig))
		if err != nil {
			done <- result{err: err}
			return
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- result{body: string(b), err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.body
	case <-time.After(2 * time.Second):
		t.Fatal("response waited for a blocked disk writer")
		return ""
	}
}

func TestAsyncMemoryLimitHotReloadAndForwarding(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	const body = "small image"
	cfg.MaxMemorySize = 2 * int64(len(body))
	writeConfig(t, m.path, cfg)
	m.reload()
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse(body), nil })}
	store := m.state.Load().store
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	for i := 0; i < 2; i++ {
		if got := readWhileWriterBlocked(t, rt, fmt.Sprintf("a.memory%d", i), "valid"); got != body {
			t.Fatal(got)
		}
	}
	if used, _ := m.writer.usage(); used != cfg.MaxMemorySize {
		t.Fatalf("unexpected reservation: %d", used)
	}
	// A lower hot limit does not revoke existing buffers, but rejects new ones.
	cfg.MaxMemorySize = int64(len(body))
	writeConfig(t, m.path, cfg)
	m.reload()
	if got := readWhileWriterBlocked(t, rt, "a.memory-full", "valid"); got != body {
		t.Fatal(got)
	}
	if got := m.stats.snapshot().Counters; got.CacheMemorySkipped != 1 || got.CacheQueued != 2 {
		t.Fatalf("wrong counters: %+v", got)
	}
	store.mu.Unlock()
	locked = false
	waitForWrites(t, m)
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("quota not released after writes")
	}
	readResponse(t, rt, blobRequest("a.after-limit", "valid"))
	if got := m.stats.snapshot().Counters.CacheWrites; got != 3 {
		t.Fatalf("memory quota did not recover: %d", got)
	}
}

func TestAsyncFullQueueNeverBlocksResponse(t *testing.T) {
	m, _, _ := newTestManager(t)
	const body = "queue image"
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse(body), nil })}
	store := m.state.Load().store
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	const total = cacheWriteQueueSize + cacheWriteWorkers + 8
	for i := 0; i < total; i++ {
		if got := readWhileWriterBlocked(t, rt, "a.queue", "valid"); got != body {
			t.Fatal(got)
		}
	}
	used, pending := m.writer.usage()
	if pending > cacheWriteQueueSize+cacheWriteWorkers || used != int64(pending*len(body)) {
		t.Fatalf("unbounded queue/buffers: %d %d", pending, used)
	}
	c := m.stats.snapshot().Counters
	if c.CacheQueueSkipped == 0 || c.CacheQueued+c.CacheQueueSkipped != total {
		t.Fatalf("queue saturation not accounted for: %+v", c)
	}
	store.mu.Unlock()
	locked = false
	waitForWrites(t, m)
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("queue quota leaked")
	}
}

func TestAsyncDisableBeforePublicationDiscardsImage(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse("image"), nil })}
	store := m.state.Load().store
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	readWhileWriterBlocked(t, rt, "a.disable-pending", "valid")
	cfg.Enabled = false
	writeConfig(t, m.path, cfg)
	m.reload()
	store.mu.Unlock()
	locked = false
	waitForWrites(t, m)
	if len(store.index) != 0 {
		t.Fatal("disabled queued image was published")
	}
	if used, _ := m.writer.usage(); used != 0 {
		t.Fatal("discarded job leaked quota")
	}
}

func TestAsyncPartialAndFailedDiskReleaseMemory(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) { return imageResponse("complete image"), nil })}
	r, err := rt.RoundTrip(blobRequest("a.partial-memory", "valid"))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	r.Body.Read(buf)
	r.Body.Close()
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("partial response retained buffers")
	}
	if err := os.RemoveAll(cfg.Directory); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Directory, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readResponse(t, rt, blobRequest("a.disk-full", "valid")); got != "complete image" {
		t.Fatal(got)
	}
	if got := m.stats.snapshot().Counters.CacheWriteErrors; got != 1 {
		t.Fatalf("disk error not accounted for: %d", got)
	}
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("disk failure leaked quota")
	}
}

func TestAsyncActiveDownloadsShareMemoryBudget(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	cfg.MaxMemorySize = cacheBufferChunk
	writeConfig(t, m.path, cfg)
	m.reload()
	body := strings.Repeat("a", 2*cacheBufferChunk)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse(body), nil
	})}
	first, err := rt.RoundTrip(blobRequest("a.active-one", "valid"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	if _, err := io.ReadFull(first.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	// Count allocated capacity, even though only one payload byte has arrived.
	if used, pending := m.writer.usage(); used != cacheBufferChunk || pending != 0 {
		t.Fatalf("active buffer not counted: used=%d pending=%d", used, pending)
	}
	m.flushStats()
	stats := loadStatsSnapshot(t, cfg.Directory)
	if stats.MemoryLimit != cacheBufferChunk || stats.BufferedBytes != cacheBufferChunk || stats.PendingWrites != 0 {
		t.Fatalf("incorrect buffer stats: %+v", stats)
	}
	if got := readResponse(t, rt, blobRequest("a.active-two", "valid")); got != body {
		t.Fatal("memory pressure truncated a forwarded response")
	}
	if c := m.stats.snapshot().Counters; c.CacheQueued != 0 || c.CacheMemorySkipped != 1 {
		t.Fatalf("wrong counters: %+v", c)
	}
	first.Body.Close()
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("closed active response leaked quota")
	}
}

func TestAsyncCloseDrainsQueuedWrites(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	store := m.state.Load().store
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return imageResponse("finished image"), nil
	})}
	store.mu.Lock()
	locked := true
	defer func() {
		if locked {
			store.mu.Unlock()
		}
	}()
	readWhileWriterBlocked(t, rt, "a.shutdown", "valid")
	done := make(chan struct{})
	go func() { m.Close(); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.writer.mu.Lock()
		closed := m.writer.closed
		m.writer.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not begin shutdown")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("shutdown discarded a queued download")
	default:
	}
	store.mu.Unlock()
	locked = false
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish after disk recovered")
	}
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("shutdown leaked buffered data")
	}
	reopened, err := openStore(cfg.Directory)
	if err != nil {
		t.Fatal(err)
	}
	r, hit := reopened.lookup("a.shutdown", time.Hour, cfg.MaxFileSize)
	if !hit {
		t.Fatal("completed image was not recoverable after shutdown")
	}
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil || string(body) != "finished image" {
		t.Fatalf("recovered image: %q %v", body, err)
	}
}

func TestAsyncMemoryConfigDefaultsAndValidation(t *testing.T) {
	path := t.TempDir() + "/cache.yaml"
	for _, value := range []string{"", "maxMemorySize: 0\n", "maxMemorySize: -1\n"} {
		if err := os.WriteFile(path, []byte("enabled: false\n"+value), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := readConfig(path)
		if value == "" {
			if err != nil || cfg.MaxMemorySize != 256<<20 {
				t.Fatalf("old config lacks memory default: %+v %v", cfg, err)
			}
		} else if err == nil {
			t.Fatalf("accepted invalid config: %s", value)
		}
	}
}

// A read already in progress may return bytes while Close is unblocking it.
// Those bytes must not refill or enqueue a buffer that Close has discarded.
type readDuringClose struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (r *readDuringClose) Read(p []byte) (int, error) {
	close(r.started)
	<-r.closed
	return copy(p, "last bytes"), io.EOF
}

func (r *readDuringClose) Close() error { r.once.Do(func() { close(r.closed) }); return nil }

func TestAsyncCloseDuringReadDiscardsCapture(t *testing.T) {
	m, _, _ := newTestManager(t)
	upstream := &readDuringClose{started: make(chan struct{}), closed: make(chan struct{})}
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		r := imageResponse("last bytes")
		r.Body = upstream
		return r, nil
	})}
	r, err := rt.RoundTrip(blobRequest("a.canceled", "valid"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(r.Body); done <- err }()
	<-upstream.started
	r.Body.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock upstream read")
	}
	if c := m.stats.snapshot().Counters; c.CacheQueued != 0 || c.IncompleteDownloads != 1 {
		t.Fatalf("canceled capture was queued: %+v", c)
	}
	if used, pending := m.writer.usage(); used != 0 || pending != 0 {
		t.Fatal("canceled read retained memory")
	}
}
