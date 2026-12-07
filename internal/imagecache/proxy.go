package imagecache

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (m *Manager) serveHTTP(ctx context.Context, conn net.Conn, network, address string, dial DialFunc) {
	transport := &http.Transport{
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx, network, address) },
		TLSClientConfig:     &tls.Config{ServerName: Host, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout: 60 * time.Second, DisableCompression: true,
	}
	defer transport.CloseIdleConnections()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "https"
			r.Out.URL.Host = Host
			r.Out.Host = r.In.Host
			// Preserve the original signed query verbatim for the upstream.
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Header.Del("Proxy-Authorization")
		},
		Transport: &cachingTransport{manager: m, upstream: transport},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream image request failed", http.StatusBadGateway)
		},
	}
	server := &http.Server{
		ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 64 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := r.Host
			if h, p, err := net.SplitHostPort(host); err == nil {
				if p != "443" {
					http.Error(w, "unexpected authority", http.StatusMisdirectedRequest)
					return
				}
				host = h
			}
			if strings.ToLower(host) != Host {
				http.Error(w, "unexpected authority", http.StatusMisdirectedRequest)
				return
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	l := &singleListener{conn: conn, done: make(chan struct{})}
	defer l.Close()
	_ = server.Serve(l)
}

// cacheID is deliberately specific to the provider's immutable blobs. Unknown
// parameters, representation variants and conditional/range requests bypass.
func cacheID(r *http.Request) (string, bool) {
	id, reason := cacheDecision(r)
	return id, reason == ""
}

func cacheDecision(r *http.Request) (string, string) {
	if r.URL == nil || !strings.HasPrefix(r.URL.EscapedPath(), "/blobs/") {
		return "", "invalid_blob_path"
	}
	id := strings.TrimPrefix(r.URL.EscapedPath(), "/blobs/")
	if !validCacheID(id) {
		return "", "invalid_blob_id"
	}
	if r.Method != http.MethodGet || r.ContentLength != 0 {
		return id, "unsupported_request"
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "if-") {
			return id, "conditional_request"
		}
	}
	for _, k := range []string{"Range", "Authorization", "Cookie", "Upgrade"} {
		if strings.Join(r.Header.Values(k), "") != "" {
			return id, "request_" + strings.ToLower(k)
		}
	}
	if hasDirective(strings.Join(r.Header.Values("Cache-Control"), ","), "no-cache", "no-store", "max-age", "min-fresh") || strings.Join(r.Header.Values("Pragma"), "") != "" {
		return id, "request_cache_control"
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return id, "invalid_query"
	}
	for k, values := range q {
		if (k != "sig" && k != "exp" && k != "data") || len(values) != 1 {
			return id, "unknown_or_duplicate_query"
		}
	}
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || exp <= 0 || q.Get("sig") == "" || q.Get("data") == "" {
		return id, "invalid_signature_fields"
	}
	// Local retention is governed by the file TTL, independently of the
	// signed URL's expiry. On a miss the unchanged URL goes to the origin,
	// which decides whether the signature still authorizes a download.
	return id, ""
}

func hasDirective(value string, names ...string) bool {
	for _, part := range strings.Split(value, ",") {
		key := strings.TrimSpace(strings.SplitN(strings.ToLower(part), "=", 2)[0])
		for _, n := range names {
			if key == n {
				return true
			}
		}
	}
	return false
}

func cacheable(resp *http.Response, max int64) bool {
	return responseCacheReason(resp, max) == ""
}

func responseCacheReason(resp *http.Response, max int64) string {
	if resp.StatusCode != http.StatusOK {
		return "response_status"
	}
	if resp.ContentLength > max {
		return "size_limit"
	}
	if len(resp.Trailer) > 0 {
		return "response_trailers"
	}
	h := resp.Header
	for _, key := range []string{"Vary", "Set-Cookie", "Content-Range", "Content-Encoding", "Expires"} {
		if strings.Join(h.Values(key), "") != "" {
			return "response_" + strings.ToLower(key)
		}
	}
	// This immutable-blob cache has a local retention policy, not an HTTP
	// revalidation implementation. Preserve explicit origin freshness rules
	// by forwarding those responses instead of storing them for the local TTL.
	if hasDirective(strings.Join(h.Values("Cache-Control"), ","), "no-store", "no-cache", "private", "max-age", "s-maxage", "must-revalidate", "proxy-revalidate") {
		return "response_cache_control"
	}
	typ := strings.ToLower(strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0]))
	if typ == "application/octet-stream" || strings.HasPrefix(typ, "image/") {
		return ""
	}
	return "response_content_type"
}

type cachingTransport struct {
	manager  *Manager
	upstream http.RoundTripper
}

func (t *cachingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	started := time.Now()
	m := t.manager
	s := m.state.Load()
	id, reason := cacheDecision(r)
	if inactive := m.inactiveReason(s); inactive != "" {
		reason = inactive
	}
	eligible := reason == ""
	if !eligible {
		m.stats.add("bypass_requests", 1)
		m.requestEvent("bypass", id, reason, 0, 0, time.Since(started))
	} else {
		resp, missReason := s.store.lookupReason(id, s.ttl, s.config.MaxFileSize)
		if missReason == "" {
			m.stats.add("hits", 1)
			m.requestEvent("hit", id, "", resp.StatusCode, resp.ContentLength, time.Since(started))
			resp.Body = &observedBody{ReadCloser: resp.Body, manager: m, id: id, hit: true}
			return resp, nil
		}
		m.stats.add("misses", 1)
		m.requestEvent("miss", id, missReason, 0, 0, time.Since(started))
	}
	// Misses download independently: a slow or failed request must not hold
	// up another engine. The store arbitrates duplicate files at publication.
	m.stats.add("upstream_requests", 1)
	resp, err := t.upstream.RoundTrip(r)
	if err != nil {
		m.stats.add("upstream_errors", 1)
		m.warnf("image cache: event=upstream_error id=%s reason=%s error_type=%T duration_ms=%.3f", id, errorReason(err), err, float64(time.Since(started))/float64(time.Millisecond))
		return nil, err
	}
	m.requestEvent("upstream_response", id, "", resp.StatusCode, resp.ContentLength, time.Since(started))
	resp.Body = &observedBody{ReadCloser: resp.Body, manager: m, id: id}
	if !eligible {
		return resp, nil
	}
	if reason := responseCacheReason(resp, s.config.MaxFileSize); reason != "" {
		m.stats.add("response_not_cacheable", 1)
		m.requestEvent("store_skipped", id, reason, resp.StatusCode, resp.ContentLength, time.Since(started))
		return resp, nil
	}
	resp.Body = &captureBody{ReadCloser: resp.Body, buffer: &memoryCapture{writer: m.writer, max: s.config.MaxFileSize, expected: resp.ContentLength}, id: id,
		header: resp.Header.Clone(), expected: resp.ContentLength, manager: m, store: s.store, started: started}
	return resp, nil
}

type captureBody struct {
	io.ReadCloser
	buffer   *memoryCapture
	id       string
	header   http.Header
	expected int64
	manager  *Manager
	store    *diskStore
	mu       sync.Mutex // Protect capture state when Close interrupts a Read.
	once     sync.Once
	started  time.Time
	received int64
}

func (b *captureBody) finish(complete bool) {
	b.once.Do(func() {
		buffer := b.buffer
		b.buffer = nil
		queued := false
		defer func() {
			if !queued {
				buffer.release()
			}
		}()
		m := b.manager
		if !complete || (b.expected >= 0 && b.received != b.expected) {
			m.stats.add("incomplete_downloads", 1)
			m.requestEvent("store_discarded", b.id, "incomplete_body", 0, b.received, time.Since(b.started))
		}
		if buffer.reason != "" {
			if buffer.reason == "size_limit" {
				m.stats.add("response_not_cacheable", 1)
			} else {
				m.stats.add("cache_memory_skipped", 1)
			}
			m.requestEvent("store_skipped", b.id, buffer.reason, 200, b.received, time.Since(b.started))
			return
		}
		if !complete || (b.expected >= 0 && b.received != b.expected) {
			return
		}
		s := b.manager.active()
		if s == nil || s.store != b.store || buffer.size > s.config.MaxFileSize {
			m.requestEvent("store_discarded", b.id, "policy_changed", 0, b.received, time.Since(b.started))
			return
		}
		// Persist only representation headers. Connection, cookies, server
		// timing and the signed response's freshness headers are not replayed.
		h := make(http.Header)
		for _, k := range []string{"Content-Type", "Content-Disposition", "ETag", "Last-Modified"} {
			if v := b.header.Values(k); len(v) > 0 {
				h[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
			}
		}
		h.Set("Content-Length", strconv.FormatInt(buffer.size, 10))
		job := &cacheWriteJob{id: b.id, store: b.store, header: h, buffer: buffer, started: b.started}
		if reason := m.writer.enqueue(job); reason != "" {
			if reason == "queue_full" {
				m.stats.add("cache_queue_skipped", 1)
			}
			m.requestEvent("store_skipped", b.id, reason, 200, b.received, time.Since(b.started))
			return
		}
		queued = true
		m.stats.add("cache_queued", 1)
		m.requestEvent("store_queued", b.id, "", 200, b.received, time.Since(b.started))
	})
}

func (b *captureBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 && b.buffer != nil {
		b.received += int64(n)
		b.buffer.write(p[:n])
	}
	if err != nil {
		b.finish(err == io.EOF)
	}
	return n, err
}

func (b *captureBody) Close() error {
	b.mu.Lock()
	b.finish(false)
	b.mu.Unlock()
	return b.ReadCloser.Close()
}
