package imagecache

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type authority struct{ cert, key []byte }

func newAuthority(t *testing.T, expired bool) authority {
	t.Helper()
	ca, err := generateAuthority(expired)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func generateAuthority(expired bool) (authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return authority{}, err
	}
	now := time.Now()
	until := now.Add(48 * time.Hour)
	if expired {
		until = now.Add(-time.Hour)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: now.Add(-72 * time.Hour), NotAfter: until, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return authority{}, err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return authority{}, err
	}
	return authority{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})}, nil
}

func writeConfig(t *testing.T, path string, cfg Config) {
	t.Helper()
	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".new", b, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T) (*Manager, Config, authority) {
	t.Helper()
	dir := t.TempDir()
	ca := newAuthority(t, false)
	cfg := Config{Enabled: true, Directory: filepath.Join(dir, "images"), TTL: "24h", CACertFile: filepath.Join(dir, "ca.crt"), CAKeyFile: filepath.Join(dir, "ca.key"), MaxFileSize: 1 << 20}
	if err := os.WriteFile(cfg.CACertFile, ca.cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CAKeyFile, ca.key, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cache.yaml")
	writeConfig(t, path, cfg)
	m := New(path, t.Logf, t.Logf)
	t.Cleanup(func() { m.Close() })
	if m.active() == nil {
		t.Fatal("cache did not initialize")
	}
	return m, cfg, ca
}

func blobRequest(id, sig string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/blobs/%s?sig=%s&exp=%d&data=opaque", Host, id, sig, time.Now().Add(time.Hour).Unix()), nil)
	return r
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func imageResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func readResponse(t *testing.T, rt http.RoundTripper, r *http.Request) string {
	t.Helper()
	resp, err := rt.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	// These tests inspect settled cache state. Async response latency tests
	// read the body directly and deliberately do not wait for publication.
	if cached, ok := rt.(*cachingTransport); ok {
		waitForWrites(t, cached.manager)
	}
	return string(b)
}

func waitForWrites(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, pending := m.writer.usage()
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background cache writes did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func cachedFilePath(t *testing.T, store *diskStore, id string) string {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	entry, ok := store.index[id]
	if !ok {
		t.Fatalf("missing indexed image %s", id)
	}
	return entry.path
}

func TestCacheSurvivesRestartAndTTLChanges(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	var calls atomic.Int32
	up := roundTripFunc(func(r *http.Request) (*http.Response, error) { calls.Add(1); return imageResponse("image bytes"), nil })
	rt := &cachingTransport{manager: m, upstream: up}
	for _, sig := range []string{"first", "second"} {
		if got := readResponse(t, rt, blobRequest("a.stable", sig)); got != "image bytes" {
			t.Fatal(got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls: %d", calls.Load())
	}
	if b, err := os.ReadFile(cachedFilePath(t, m.state.Load().store, "a.stable")); err != nil || string(b) != "image bytes" {
		t.Fatalf("raw ID file: %q %v", b, err)
	}
	m.Close()
	orphan := filepath.Join(cfg.Directory, ".download-abandoned")
	if err := os.WriteFile(orphan, []byte("incomplete image"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := New(m.path, t.Logf, t.Logf)
	defer restarted.Close()
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("startup did not clean abandoned staging file")
	}
	if len(restarted.state.Load().store.index) != 1 {
		t.Fatal("startup did not rebuild index")
	}
	rt.manager = restarted
	readResponse(t, rt, blobRequest("a.stable", "third"))
	if calls.Load() != 1 {
		t.Fatal("restart downloaded cached image")
	}
	cfg.TTL = "1ns"
	writeConfig(t, m.path, cfg)
	restarted.reload()
	readResponse(t, rt, blobRequest("a.stable", "fourth"))
	if calls.Load() != 2 {
		t.Fatal("new TTL did not apply to existing file")
	}
}

func TestHotReloadAndCertificateFailure(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	cfg.Enabled = false
	writeConfig(t, m.path, cfg)
	deadline := time.Now().Add(5 * time.Second)
	for m.state.Load().config.Enabled && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if m.active() != nil || m.state.Load().config.Enabled {
		t.Fatal("automatic reload did not disable cache")
	}
	if err := os.WriteFile(m.path, []byte("enabled: [broken"), 0600); err != nil {
		t.Fatal(err)
	}
	m.reload()
	if m.state.Load().config.Enabled {
		t.Fatal("invalid config replaced last good policy")
	}
	cfg.Enabled = true
	writeConfig(t, m.path, cfg)
	expired := newAuthority(t, true)
	os.WriteFile(cfg.CACertFile, expired.cert, 0600)
	os.WriteFile(cfg.CAKeyFile, expired.key, 0600)
	m.reload()
	if m.active() != nil {
		t.Fatal("expired CA did not disable interception")
	}
	var called bool
	_, err := m.Dial(context.Background(), "tcp", Host+":443", func(context.Context, string, string) (net.Conn, error) { called = true; return nil, io.EOF })
	if !called || err != io.EOF {
		t.Fatal("expired CA did not use normal upstream dial")
	}
	ca := newAuthority(t, false)
	os.WriteFile(cfg.CACertFile, ca.cert, 0600)
	os.WriteFile(cfg.CAKeyFile, ca.key, 0600)
	m.reload()
	if m.active() == nil {
		t.Fatal("repaired CA did not restore interception")
	}
}

func TestDefaultTTLAndInvalidDurations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.yaml")
	os.WriteFile(path, []byte("enabled: false\n"), 0600)
	_, ttl, err := readConfig(path)
	if err != nil || ttl != 24*time.Hour {
		t.Fatalf("default TTL: %s %v", ttl, err)
	}
	for _, value := range []string{"0s", "-1h", "1d"} {
		os.WriteFile(path, []byte("ttl: "+value+"\n"), 0600)
		if _, _, err = readConfig(path); err == nil {
			t.Fatalf("accepted invalid ttl %s", value)
		}
	}
}

func TestConcurrentDownloadsPublishOneCompleteFile(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	var calls atomic.Int32
	const parallel = 30
	started := make(chan struct{})
	bodyFor := func(sig string) string { return strings.Repeat("image-"+sig+"/", 1000) }
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == parallel {
			close(started)
		}
		select {
		case <-started:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		// Different payloads make an interleaved file or mismatched metadata
		// observable even though production blob IDs represent immutable data.
		sig := r.URL.Query().Get("sig")
		resp := imageResponse(bodyFor(sig))
		resp.Header.Set("ETag", "\""+sig+"\"")
		return resp, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, parallel)
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := rt.RoundTrip(blobRequest("a.concurrent", fmt.Sprint(i)).WithContext(ctx))
			if err != nil {
				errs <- err
				return
			}
			b, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil || string(b) != bodyFor(fmt.Sprint(i)) {
				errs <- fmt.Errorf("body %q: %v", b, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if calls.Load() != parallel {
		t.Fatalf("expected independent downloads, got %d", calls.Load())
	}
	waitForWrites(t, m)
	cached, hit := m.state.Load().store.lookup("a.concurrent", cfg.MaxFileSize)
	if !hit {
		t.Fatal("no complete cache file was published")
	}
	defer cached.Body.Close()
	body, err := io.ReadAll(cached.Body)
	sig := strings.Trim(cached.Header.Get("ETag"), "\"")
	if err != nil || sig == "" || string(body) != bodyFor(sig) {
		t.Fatalf("mixed payload/metadata: etag=%q bytes=%d err=%v", sig, len(body), err)
	}
	disk, err := os.ReadFile(cachedFilePath(t, m.state.Load().store, "a.concurrent"))
	if err != nil || string(disk) != string(body) {
		t.Fatal("ID file differs from published response")
	}
	leftovers, err := filepath.Glob(filepath.Join(cfg.Directory, ".download-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v %v", leftovers, err)
	}
}

func TestSlowDuplicateDoesNotBlockOrReplaceFirstCompleteFile(t *testing.T) {
	m, _, _ := newTestManager(t)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return imageResponse(r.URL.Query().Get("sig")), nil
	})}
	slow, err := rt.RoundTrip(blobRequest("a.duplicate", "slow"))
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Body.Close()
	// Keep the first body unread. Another request must finish independently.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if got := readResponse(t, rt, blobRequest("a.duplicate", "fast").WithContext(ctx)); got != "fast" {
		t.Fatal(got)
	}
	path := cachedFilePath(t, m.state.Load().store, "a.duplicate")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(slow.Body); err != nil || string(b) != "slow" {
		t.Fatalf("slow client response: %q %v", b, err)
	}
	if got := readResponse(t, rt, blobRequest("a.duplicate", "later")); got != "fast" {
		t.Fatalf("late download replaced published cache: %q", got)
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("discarded duplicate changed retention time")
	}
}

func TestFailureAndUnsupportedRequestsDoNotPoisonCache(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	var calls atomic.Int32
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := imageResponse("original bytes")
		if r.URL.Query().Get("sig") == "bad" {
			resp.StatusCode = 403
		}
		return resp, nil
	})}
	readResponse(t, rt, blobRequest("a.failure", "bad"))
	readResponse(t, rt, blobRequest("a.failure", "good"))
	if calls.Load() != 2 {
		t.Fatal("cached an error")
	}
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Range", "bytes=0-1") },
		func(r *http.Request) { r.URL.RawQuery += "&width=100" },
		func(r *http.Request) { r.Header.Set("If-None-Match", "tag") },
		func(r *http.Request) { r.Header.Set("Cookie", "private=1") },
		func(r *http.Request) { r.Header["Cache-Control"] = []string{"public", "no-cache"} },
		func(r *http.Request) { r.Header.Set("Cache-Control", "max-age=0") },
		func(r *http.Request) { r.URL.RawQuery = "sig=invalid&exp=not-a-timestamp&data=x" },
	} {
		r := blobRequest("a.failure", "good")
		mutate(r)
		before := calls.Load()
		readResponse(t, rt, r)
		if calls.Load() != before+1 {
			t.Fatal("unsupported request reused cache")
		}
	}
	// A vanished file is a miss, never a failed image request.
	os.Remove(cachedFilePath(t, m.state.Load().store, "a.failure"))
	before := calls.Load()
	readResponse(t, rt, blobRequest("a.failure", "new"))
	if calls.Load() != before+1 {
		t.Fatal("missing file was not fetched")
	}
	// An unwritable/unavailable store must not corrupt a successful download.
	os.RemoveAll(cfg.Directory)
	if got := readResponse(t, rt, blobRequest("a.disk-error", "good")); got != "original bytes" {
		t.Fatal(got)
	}
}

func TestOriginCacheDirectivesBypassDisk(t *testing.T) {
	m, _, _ := newTestManager(t)
	for i, headers := range []http.Header{
		{"Cache-Control": {"public", "no-store"}},
		{"Cache-Control": {"max-age=0"}},
		{"Cache-Control": {"max-age=60"}},
		{"Cache-Control": {"s-maxage=60"}},
		{"Cache-Control": {"must-revalidate"}},
		{"Expires": {time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)}},
		{"Vary": {"", "Accept"}},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var calls int
			rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				resp := imageResponse("image")
				for key, values := range headers {
					resp.Header[key] = values
				}
				return resp, nil
			})}
			for _, sig := range []string{"first", "second"} {
				readResponse(t, rt, blobRequest(fmt.Sprintf("a.origin_policy_%d", i), sig))
			}
			if calls != 2 {
				t.Fatalf("origin policy was overridden: %v", headers)
			}
		})
	}
}

func TestPartialAndOversizeBodiesAreNotStored(t *testing.T) {
	m, cfg, _ := newTestManager(t)
	cfg.MaxFileSize = 4
	writeConfig(t, m.path, cfg)
	m.reload()
	var calls atomic.Int32
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		r := imageResponse("too large")
		r.ContentLength = -1
		return r, nil
	})}
	for i := 0; i < 2; i++ {
		if got := readResponse(t, rt, blobRequest("a.large", "good")); got != "too large" {
			t.Fatal(got)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("oversize response cached")
	}
	cfg.MaxFileSize = 100
	writeConfig(t, m.path, cfg)
	m.reload()
	r, _ := rt.RoundTrip(blobRequest("a.partial", "good"))
	buf := make([]byte, 2)
	r.Body.Read(buf)
	r.Body.Close()
	if _, hit := m.state.Load().store.lookup("a.partial", 100); hit {
		t.Fatal("partial body cached")
	}
}

// crypto/x509 loads system roots once per process, including across -count runs.
// Only the origin CA is shared. Each run creates a fresh proxy CA and origin leaf.
var testOriginCA = sync.OnceValues(func() (authority, error) { return generateAuthority(false) })

func TestTLSCacheHitWithoutUpstreamAndFailOpen(t *testing.T) {
	m, cfg, proxyCA := newTestManager(t)
	originCA, err := testOriginCA()
	if err != nil {
		t.Fatal(err)
	}
	originCert, _, err := makeCertificate(originCA.cert, originCA.key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// The production transport uses the OS trust store. Provide a real trusted
	// test origin CA rather than disabling server certificate verification.
	rootFile := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(rootFile, originCA.cert, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", rootFile)
	t.Setenv("SSL_CERT_DIR", t.TempDir())
	var requests, dials atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		io.WriteString(w, "tls image")
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{*originCert}}
	origin.StartTLS()
	defer origin.Close()
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", origin.Listener.Addr().String())
	}
	newClient := func(trustProxy bool) *http.Client {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(originCA.cert)
		if trustProxy {
			roots.AppendCertsFromPEM(proxyCA.cert)
		}
		tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(ctx context.Context, n, a string) (net.Conn, error) { return m.Dial(ctx, n, a, dial) }}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}
	client := newClient(true)
	get := func(client *http.Client, id, sig string) error {
		resp, err := client.Get(blobRequest(id, sig).URL.String())
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || string(b) != "tls image" {
			return fmt.Errorf("response %d %q %v", resp.StatusCode, b, err)
		}
		return nil
	}
	if err := get(client, "a.tls", "one"); err != nil {
		t.Fatal(err)
	}
	// Receiving the last byte can precede both the server's EOF read and its
	// enqueue, so wait for publication rather than an empty writer queue.
	for deadline := time.Now().Add(5 * time.Second); ; {
		s := m.state.Load().store
		s.indexMu.RLock()
		_, exists := s.index["a.tls"]
		s.indexMu.RUnlock()
		if exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("TLS response was not cached")
		}
		time.Sleep(time.Millisecond)
	}
	before := dials.Load()
	if err := get(client, "a.tls", "two"); err != nil {
		t.Fatal(err)
	}
	if dials.Load() != before || requests.Load() != 1 {
		t.Fatalf("hit contacted origin: dials=%d requests=%d", dials.Load(), requests.Load())
	}
	// SOCKS clients may supply an IP after local DNS resolution; SNI still
	// selects the blob cache without an upstream connection on a warm hit.
	ipClient := newClient(true)
	ipClient.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return m.Dial(ctx, "tcp", "127.0.0.1:443", dial)
	}
	if err := get(ipClient, "a.tls", "ip-target"); err != nil {
		t.Fatal(err)
	}
	if dials.Load() != before {
		t.Fatal("IP target cache hit contacted upstream")
	}
	t.Run("shared connections honor target and hot reload", func(t *testing.T) {
		policy := cfg
		setSharing := func(enabled bool) {
			policy.ShareUpstreamConnections = enabled
			writeConfig(t, m.path, policy)
			m.reload()
		}
		setSharing(true)
		defer setSharing(false)
		direct := m.NewDirectDialer(dial)
		defer direct.CloseIdleConnections()
		pooled := newClient(true)
		pooled.Transport.(*http.Transport).DialContext = direct.Dial
		ip := newClient(true)
		ip.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return direct.Dial(ctx, "tcp", "127.0.0.1:443")
		}
		start := m.stats.snapshot().Counters
		first := dials.Load()
		for i, c := range []*http.Client{pooled, pooled, ip, pooled, pooled} {
			if i == 3 {
				setSharing(false)
			}
			if err := get(c, fmt.Sprintf("a.new-%d", i), "signature"); err != nil {
				t.Fatal(err)
			}
		}
		if delta := dials.Load() - first; delta != 4 {
			t.Fatalf("expected only the second miss to reuse a connection, got %d dials", delta)
		}
		end := m.stats.snapshot().Counters
		if end.MissConnections-start.MissConnections != 5 || end.MissReusedConnections-start.MissReusedConnections != 1 {
			t.Fatalf("unexpected connection counts: before=%+v after=%+v", start, end)
		}
	})
	// A live TLS session stays usable after disabling the feature: it forwards
	// HTTP without caching, while newly accepted sessions use raw TLS tunnels.
	keepalive := newClient(true)
	keepalive.Transport.(*http.Transport).DisableKeepAlives = false
	if err := get(keepalive, "a.keepalive", "one"); err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = false
	writeConfig(t, m.path, cfg)
	m.reload()
	beforeRequests := requests.Load()
	if err := get(keepalive, "a.keepalive", "two"); err != nil {
		t.Fatalf("disable interrupted existing TLS session: %v", err)
	}
	if requests.Load() != beforeRequests+1 {
		t.Fatal("disabled cache still served a hit on existing TLS session")
	}
	keepalive.Transport.(*http.Transport).CloseIdleConnections()
	cfg.Enabled = true
	writeConfig(t, m.path, cfg)
	m.reload()
	// A client that does not trust the proxy fails its first handshake; the
	// following connection must be a transparent, origin-authenticated tunnel.
	untrusted := newClient(false)
	if err := get(untrusted, "a.other", "one"); err == nil {
		t.Fatal("untrusted proxy CA unexpectedly accepted")
	}
	deadline := time.Now().Add(time.Second)
	for m.bypassUntil.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := get(untrusted, "a.other", "two"); err != nil {
		t.Fatalf("post-handshake failure did not bypass: %v", err)
	}
	m.bypassUntil.Store(0)
	// Expired CA is detected before sending any proxy TLS bytes, so even the
	// first request succeeds via the original TLS endpoint.
	expired := newAuthority(t, true)
	os.WriteFile(cfg.CACertFile, expired.cert, 0600)
	os.WriteFile(cfg.CAKeyFile, expired.key, 0600)
	m.reload()
	if err := get(untrusted, "a.expired", "one"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(cfg.CACertFile, proxyCA.cert, 0600)
	os.WriteFile(cfg.CAKeyFile, proxyCA.key, 0600)
	m.reload()
	origin.Close()
	before = dials.Load()
	if err := get(client, "a.tls", "three"); err != nil {
		t.Fatalf("warm cache needs live origin: %v", err)
	}
	if dials.Load() != before {
		t.Fatal("offline hit dialed origin")
	}
}

func BenchmarkRebuildIndex(b *testing.B) {
	dir := b.TempDir()
	for i := 0; i < 10000; i++ {
		hour := filepath.Join(dir, hourDirectory(time.Now().Add(-time.Duration(i%24)*time.Hour)))
		if err := os.MkdirAll(hour, 0700); err != nil {
			b.Fatal(err)
		}
		f, err := os.Create(filepath.Join(hour, fmt.Sprintf("a.bench_%d", i)))
		if err != nil {
			b.Fatal(err)
		}
		// Sparse files make it obvious that startup does not load image bodies.
		if err := f.Truncate(1 << 20); err != nil {
			b.Fatal(err)
		}
		f.Close()
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := openStore(dir, 24*time.Hour)
		if err != nil || len(s.index) != 10000 {
			b.Fatalf("index: %v", err)
		}
	}
}
