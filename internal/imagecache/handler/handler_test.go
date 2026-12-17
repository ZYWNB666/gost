package handler

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-gost/core/auth"
	"github.com/go-gost/core/chain"
	coreHandler "github.com/go-gost/core/handler"
	"github.com/go-gost/gost/internal/imagecache"
	xlogger "github.com/go-gost/x/logger"
	"github.com/go-gost/x/metadata"
	"golang.org/x/net/proxy"
	"gopkg.in/yaml.v3"
)

type countingRouter struct {
	chain.Router
	address string
	calls   atomic.Int32
}

func (r *countingRouter) Dial(ctx context.Context, network, address string, opts ...chain.DialOption) (net.Conn, error) {
	r.calls.Add(1)
	return (&net.Dialer{}).DialContext(ctx, "tcp", r.address)
}
func (r *countingRouter) Options() *chain.RouterOptions { return &chain.RouterOptions{} }

type engineAuth struct{}

func (engineAuth) Authenticate(_ context.Context, user, password string, _ ...auth.Option) (string, bool) {
	return user, user == "engine" && password == "secret"
}

type integrationAuthority struct {
	der []byte
	key *ecdsa.PrivateKey
}

// crypto/x509 caches the system roots for the lifetime of the test process.
// Keep that CA stable across -count runs, but recreate the files and leaf each time.
var integrationCA = sync.OnceValues(func() (integrationAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return integrationAuthority{}, err
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "integration CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	return integrationAuthority{der: der, key: key}, err
})

func proxyCA(t *testing.T, dir string) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	root, err := integrationCA()
	if err != nil {
		t.Fatal(err)
	}
	der, key := root.der, root.key
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "ca.crt"), certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "ca.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0600); err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{imagecache.Host}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return roots, tls.Certificate{Certificate: [][]byte{leafDER, der}, PrivateKey: key}
}

func startProxy(t *testing.T, h coreHandler.Handler) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		l.Close()
		if c, ok := h.(io.Closer); ok {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go h.Handle(ctx, c)
		}
	}()
	return l.Addr().String()
}

func TestHTTPAndSOCKSShareCacheAndPreserveAuthentication(t *testing.T) {
	dir := t.TempDir()
	roots, cert := proxyCA(t, dir)
	t.Setenv("SSL_CERT_FILE", filepath.Join(dir, "ca.crt"))
	t.Setenv("SSL_CERT_DIR", t.TempDir())
	var requests atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("exp") == "1" {
			http.Error(w, "signature expired", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("sig") == "" {
			t.Error("original signature removed")
		}
		w.Header().Set("Content-Type", "image/png")
		if r.URL.Path != "/blobs/a.shared" {
			io.WriteString(w, r.URL.RequestURI())
			return
		}
		io.WriteString(w, "raw image bytes")
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	origin.StartTLS()
	defer origin.Close()
	router := &countingRouter{address: origin.Listener.Addr().String()}
	cfgPath := filepath.Join(dir, "cache.yaml")
	cfg := imagecache.Config{Enabled: true, Directory: filepath.Join(dir, "images"), TTL: "24h", CACertFile: filepath.Join(dir, "ca.crt"), CAKeyFile: filepath.Join(dir, "ca.key"), MaxFileSize: 1 << 20, StatsInterval: "1s", ShareUpstreamConnections: true}
	data, _ := yaml.Marshal(cfg)
	os.WriteFile(cfgPath, data, 0600)
	opts := []coreHandler.Option{coreHandler.RouterOption(router), coreHandler.LoggerOption(xlogger.Nop()), coreHandler.AutherOption(engineAuth{})}
	httpHandler := NewHTTP(opts...)
	socksHandler := NewSOCKS5(opts...)
	for _, h := range []coreHandler.Handler{httpHandler, socksHandler} {
		if err := h.Init(metadata.NewMetadata(map[string]any{"imageCache.config": cfgPath})); err != nil {
			t.Fatal(err)
		}
	}
	httpAddress := startProxy(t, httpHandler)
	socksAddress := startProxy(t, socksHandler)
	pool.Lock()
	references := pool.entries[cfgPath].references
	pool.Unlock()
	if references != 2 {
		t.Fatalf("expected one shared manager, references=%d", references)
	}
	// Authentication is checked by the original handler before cache access.
	c, err := net.Dial("tcp", httpAddress)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", imagecache.Host, imagecache.Host)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c.Close()
	if resp.StatusCode != 407 || router.calls.Load() != 0 {
		t.Fatal("unauthenticated request reached cache/upstream")
	}
	proxyURL, _ := url.Parse("http://engine:secret@" + httpAddress)
	httpTransport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
	defer httpTransport.CloseIdleConnections()
	socksDialer, err := proxy.SOCKS5("tcp", socksAddress, &proxy.Auth{User: "engine", Password: "secret"}, proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	socksTransport := &http.Transport{DialContext: socksDialer.(proxy.ContextDialer).DialContext, TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
	defer socksTransport.CloseIdleConnections()
	for i, tr := range []*http.Transport{httpTransport, socksTransport, httpTransport} {
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		exp := time.Now().Add(time.Hour).Unix()
		if i > 0 {
			// Both proxy protocols must serve retained data for an expired
			// URL without contacting an origin that would reject it.
			exp = 1
		}
		url := fmt.Sprintf("https://%s/blobs/a.shared?sig=signature%d&exp=%d&data=opaque", imagecache.Host, i, exp)
		r, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != 200 || string(body) != "raw image bytes" {
			t.Fatalf("response %d %q %v", r.StatusCode, body, err)
		}
		if i == 0 {
			// Client completion no longer implies publication. Wait for the
			// reported disk commit before testing expired-URL cache hits.
			deadline := time.Now().Add(5 * time.Second)
			for {
				var stats struct {
					Counters struct {
						CacheWrites int `json:"cache_writes"`
					} `json:"counters"`
				}
				data, err := os.ReadFile(filepath.Join(cfg.Directory, "stats.json"))
				if err == nil && json.Unmarshal(data, &stats) == nil && stats.Counters.CacheWrites == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("background cache write was not reported")
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	if requests.Load() != 1 || router.calls.Load() != 1 {
		t.Fatalf("cache did not span proxy protocols: requests=%d dials=%d", requests.Load(), router.calls.Load())
	}
	if httpHandler.(*wrapped).direct != nil || socksHandler.(*wrapped).direct != nil {
		t.Fatal("authenticated handlers must keep connections tunnel-local")
	}
	t.Run("direct miss pools", func(t *testing.T) {
		testDirectMissPools(t, cfgPath, origin.Listener.Addr().String(), roots)
	})
}

func testDirectMissPools(t *testing.T, cfgPath, address string, roots *x509.CertPool) {
	// These services share an image index but must never share a dial path.
	router := &countingRouter{address: address}
	opts := []coreHandler.Option{coreHandler.RouterOption(router), coreHandler.LoggerOption(xlogger.Nop())}
	httpHandler, socksHandler := NewHTTP(opts...), NewSOCKS5(opts...)
	for _, h := range []coreHandler.Handler{httpHandler, socksHandler} {
		if err := h.Init(metadata.NewMetadata(map[string]any{"imageCache.config": cfgPath})); err != nil {
			t.Fatal(err)
		}
	}
	httpURL, _ := url.Parse("http://" + startProxy(t, httpHandler))
	socksURL, _ := url.Parse("socks5h://" + startProxy(t, socksHandler))
	get := func(proxyURL *url.URL, id string, bypass bool, wantDials int32) {
		t.Helper()
		// Each call establishes a fresh engine-side connection.
		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		path := "/blobs/" + id + "?data=opaque&sig=" + id + "%2B&exp=2000000000"
		req, err := http.NewRequest(http.MethodGet, "https://"+imagecache.Host+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if bypass {
			req.Header.Set("Authorization", "Bearer test")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || string(body) != path {
			t.Fatalf("unexpected response for %s: status=%d body=%q err=%v", id, resp.StatusCode, body, err)
		}
		if got := router.calls.Load(); got != wantDials {
			t.Fatalf("%s: got %d upstream dials, want %d", id, got, wantDials)
		}
	}
	get(httpURL, "a.http1", false, 1)
	get(httpURL, "a.http2", false, 1)
	get(httpURL, "a.auth", true, 2)
	get(socksURL, "a.socks1", false, 3)
	get(socksURL, "a.socks2", false, 3)
	get(httpURL, "a.http3", false, 3)
}
