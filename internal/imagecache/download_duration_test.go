package imagecache

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDownloadDurationMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, _ := newObservedManager(t)
		const id = "a.timed"
		m.infof = func(format string, args ...any) {
			msg := fmt.Sprintf(format, args...)
			switch {
			case strings.Contains(msg, "event=miss "):
				time.Sleep(10 * time.Millisecond) // Before upstream RoundTrip.
			case strings.Contains(msg, "event=store id=a.busy"):
				time.Sleep(time.Second) // Keep the worker busy after its first write.
			}
		}
		rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := imageResponse("image")
			if r.URL.Path == "/blobs/"+id {
				tr := httptrace.ContextClientTrace(r.Context())
				tr.GetConn(Host)
				tr.DNSStart(httptrace.DNSStartInfo{})
				time.Sleep(125 * time.Microsecond)
				tr.DNSDone(httptrace.DNSDoneInfo{})
				tr.ConnectStart("tcp", Host)
				time.Sleep(250 * time.Microsecond)
				tr.ConnectDone("tcp", Host, nil)
				tr.TLSHandshakeStart()
				time.Sleep(500 * time.Microsecond)
				tr.TLSHandshakeDone(tls.ConnectionState{}, nil)
				tr.GotConn(httptrace.GotConnInfo{})
				time.Sleep(250 * time.Microsecond)
				tr.WroteRequest(httptrace.WroteRequestInfo{})
				time.Sleep(1750 * time.Microsecond)
				tr.GotFirstResponseByte()
				time.Sleep(250 * time.Microsecond)
				reader, writer := io.Pipe()
				resp.Body = reader
				go func() {
					io.WriteString(writer, "image")
					time.Sleep(5250 * time.Microsecond)
					writer.Close()
				}()
			}
			return resp, nil
		})}
		for i := range cacheWriteWorkers {
			readWhileWriterBlocked(t, rt, fmt.Sprintf("a.busy%d", i), "valid")
		}
		synctest.Wait()
		readWhileWriterBlocked(t, rt, id, "valid")
		if _, pending := m.writer.usage(); pending != cacheWriteWorkers+1 {
			t.Fatalf("expected the measured download to be queued, pending=%d", pending)
		}
		waitForWrites(t, m)
		path := metadataPath(cachedFilePath(t, m.state.Load().store, id))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var meta struct {
			DurationMS float64        `json:"download_duration_ms"`
			Timings    map[string]any `json:"timings"`
		}
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatal(err)
		}
		if meta.DurationMS != 8.375 {
			t.Fatalf("download_duration_ms = %v, want 3.125 ms to headers + 5.250 ms to EOF", meta.DurationMS)
		}
		for name, want := range map[string]any{
			"connection_reused": false, "attempts": 1.0, "connection_acquire_ms": 0.875,
			"dns_ms": 0.125, "tcp_connect_ms": 0.25, "tls_handshake_ms": 0.5,
			"request_write_ms": 0.25, "wait_first_byte_ms": 1.75, "ttfb_ms": 2.875,
			"response_headers_ms": 0.25, "response_body_ms": 5.25,
		} {
			if got := meta.Timings[name]; got != want {
				t.Errorf("timings.%s = %v, want %v", name, got, want)
			}
		}
	})
}

func TestDownloadTraceReuseAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stats := newCacheStats()
		d := new(downloadTrace)
		tr := d.clientTrace(stats)
		start := time.Now()
		tr.GetConn(Host)
		tr.GotConn(httptrace.GotConnInfo{Reused: true})
		tr.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrClosedPipe})
		time.Sleep(10 * time.Millisecond)
		tr.GetConn(Host)
		// A returned idle connection wins over a concurrent dial.
		tr.DNSStart(httptrace.DNSStartInfo{})
		tr.DNSDone(httptrace.DNSDoneInfo{})
		tr.ConnectStart("tcp", Host)
		time.Sleep(time.Millisecond)
		tr.GotConn(httptrace.GotConnInfo{Reused: true})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		time.Sleep(2 * time.Millisecond)
		tr.GotFirstResponseByte()
		got := d.snapshot(start, time.Now())
		tr.ConnectDone("tcp", Host, nil)
		if got.ConnectionReused == nil || !*got.ConnectionReused || got.DNSMS != nil || got.TCPConnectMS != nil || got.TLSHandshakeMS != nil {
			t.Fatalf("unexpected dial charges on reuse: %+v", got)
		}
		if got.Attempts != 2 || got.RetryMS != 10 || got.ConnectionAcquireMS == nil || *got.ConnectionAcquireMS != 1 ||
			got.TTFBMS == nil || *got.TTFBMS != 13 || got.WaitFirstByteMS == nil || *got.WaitFirstByteMS != 2 {
			t.Fatalf("retry timing: %+v", got)
		}
		if c := stats.snapshot().Counters; c.MissConnections != 2 || c.MissReusedConnections != 2 {
			t.Fatalf("miss connection counters changed: %+v", c)
		}
	})
}

func TestDownloadTraceMissingOrAmbiguousPhases(t *testing.T) {
	d := new(downloadTrace)
	tr := d.clientTrace(newCacheStats())
	start := time.Now()
	tr.GetConn(Host)
	tr.ConnectStart("tcp6", "v6")
	tr.ConnectStart("tcp4", "v4")
	tr.ConnectDone("tcp4", "v4", nil)
	tr.GotConn(httptrace.GotConnInfo{})
	got := d.snapshot(start, time.Now())
	if got.ConnectionAcquireMS == nil || got.TCPConnectMS != nil || got.TTFBMS != nil ||
		got.WaitFirstByteMS != nil || got.ResponseHeadersMS != nil || got.RequestWriteMS != nil {
		t.Fatalf("unobserved timings should be null: %+v", got)
	}
}

func TestMetadataSizeLimitIncludesTimings(t *testing.T) {
	m, _, logs := newObservedManager(t)
	var calls int
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		resp := imageResponse("image")
		n := 32520 // Fits the old metadata limit until the timings are added.
		if r.URL.Path == "/blobs/a.oversize" {
			n = 70000
		}
		resp.Header.Set("Content-Disposition", "inline; filename="+strings.Repeat("a", n))
		return resp, nil
	})}
	for _, id := range []string{"a.large", "a.large", "a.oversize"} {
		if got := readResponse(t, rt, blobRequest(id, "test")); got != "image" {
			t.Fatal("metadata size affected the forwarded body")
		}
	}
	if calls != 2 {
		t.Errorf("expected a readable cached copy, got %d origin calls", calls)
	}
	if info, _ := logs.read(); !strings.Contains(info, "event=store_skipped id=a.oversize reason=metadata_size_limit") {
		t.Error("oversized metadata should never be published")
	}
}

func TestCacheRequiresCompleteHTTP1Framing(t *testing.T) {
	for _, tc := range []struct {
		name, wire, want string
		store            bool
	}{
		{"connection close", "\r\npartial", "partial", false},
		{"empty", "Content-Length: 0\r\n\r\n", "", false},
		{"short content length", "Content-Length: 32\r\n\r\npartial", "partial", false},
		{"short chunked", "Transfer-Encoding: chunked\r\n\r\n7\r\npartial", "partial", false},
		{"complete chunked", "Transfer-Encoding: chunked\r\n\r\n7\r\npayload\r\n0\r\n\r\n", "payload", true},
		{"complete content length", "Content-Length: 7\r\n\r\npayload", "payload", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := newObservedManager(t)
			rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				wire := "HTTP/1.1 200 OK\r\nContent-Type: image/webp\r\nConnection: close\r\n" + tc.wire
				return http.ReadResponse(bufio.NewReader(strings.NewReader(wire)), req)
			})}
			resp, err := rt.RoundTrip(blobRequest("a.framing", "test"))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != tc.want || (tc.store && err != nil) {
				t.Fatalf("response %q %v", body, err)
			}
			waitForWrites(t, m)
			if c := m.stats.snapshot().Counters; (c.CacheWrites == 1) != tc.store {
				t.Fatalf("store=%v, counters=%+v", tc.store, c)
			}
		})
	}
}
