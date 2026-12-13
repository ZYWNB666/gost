package imagecache

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
)

func makeCertificate(certPEM, keyPEM []byte, now time.Time) (*tls.Certificate, time.Time, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, time.Time{}, err
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, time.Time{}, err
	}
	if !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 || now.Before(ca.NotBefore) || !now.Add(time.Minute).Before(ca.NotAfter) {
		return nil, time.Time{}, errors.New("CA is not a currently valid signing certificate")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, time.Time{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, time.Time{}, err
	}
	until := now.Add(24 * time.Hour)
	if ca.NotAfter.Before(until) {
		until = ca.NotAfter
	}
	notBefore := now.Add(-time.Minute)
	if ca.NotBefore.After(notBefore) {
		notBefore = ca.NotBefore
	}
	leaf := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: Host}, DNSNames: []string{Host},
		NotBefore: notBefore, NotAfter: until, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, pair.PrivateKey)
	if err != nil {
		return nil, time.Time{}, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, time.Time{}, err
	}
	return &tls.Certificate{Certificate: append([][]byte{der}, pair.Certificate...), PrivateKey: key, Leaf: parsed}, until, nil
}

// DialFunc retains GOST's configured chain, DNS, interface and dial options.
type DialFunc func(context.Context, string, string) (net.Conn, error)

// Dial returns a local tunnel only when the feature and CA are healthy. IP
// targets are inspected as well, allowing SOCKS clients that resolve locally.
func (m *Manager) Dial(ctx context.Context, network, address string, upstream DialFunc) (net.Conn, error) {
	return (&Dialer{manager: m, upstream: upstream}).Dial(ctx, network, address)
}

func (d *Dialer) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	m, upstream := d.manager, d.upstream
	host, port, err := net.SplitHostPort(address)
	if err != nil || !strings.HasPrefix(network, "tcp") || port != "443" || (strings.ToLower(host) != Host && net.ParseIP(host) == nil) {
		return upstream(ctx, network, address)
	}
	if reason := m.inactiveReason(m.state.Load()); reason != "" {
		if strings.ToLower(host) == Host {
			m.bypassConnection(reason)
		}
		return upstream(ctx, network, address)
	}
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		stop := context.AfterFunc(ctx, func() { server.Close() })
		stopManager := context.AfterFunc(m.ctx, func() { server.Close() })
		defer stop()
		defer stopManager()
		d.serveTunnel(ctx, server, network, address)
	}()
	// SOCKS5 requires a valid BND.ADDR. net.Pipe's "pipe" address cannot be
	// encoded as a SOCKS address, so expose a valid unspecified TCP endpoint.
	return &pipeConn{Conn: client}, nil
}

type pipeConn struct{ net.Conn }

func (c *pipeConn) LocalAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4zero} }
func (c *pipeConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4zero} }

// helloConn captures input and discards all TLS probe output. The probe stops
// inside GetConfigForClient, before anything is sent to the actual client.
// This lets an unsupported client or unhealthy CA use the untouched tunnel.
type helloConn struct {
	net.Conn
	prefix bytes.Buffer
}

func (c *helloConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *helloConn) Read(p []byte) (int, error) {
	remaining := (128 << 10) - c.prefix.Len()
	if remaining <= 0 {
		return 0, errors.New("ClientHello exceeds inspection limit")
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	n, err := c.Conn.Read(p)
	c.prefix.Write(p[:n])
	return n, err
}

type replayConn struct {
	net.Conn
	reader io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (d *Dialer) serveTunnel(ctx context.Context, conn net.Conn, network, address string) {
	m := d.manager
	probe := &helloConn{Conn: conn}
	var hello *tls.ClientHelloInfo
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_ = tls.Server(probe, &tls.Config{
		MinVersion: tls.VersionTLS10,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			hello = h
			return nil, errors.New("ClientHello inspected")
		},
	}).HandshakeContext(ctx)
	conn.SetReadDeadline(time.Time{})
	replayed := &replayConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(probe.prefix.Bytes()), conn)}
	s := m.state.Load()
	reason := m.inactiveReason(s)
	if reason == "" {
		switch {
		case hello == nil:
			reason = "unreadable_client_hello"
		case strings.ToLower(hello.ServerName) != Host:
			reason = "sni_mismatch"
		case !supportsHTTP1(hello.SupportedProtos):
			reason = "unsupported_alpn"
		case hello.SupportsCertificate(s.certificate) != nil:
			reason = "unsupported_certificate"
		}
	}
	if reason != "" {
		host, _, _ := net.SplitHostPort(address)
		if strings.ToLower(host) == Host || (hello != nil && strings.ToLower(hello.ServerName) == Host) {
			m.bypassConnection(reason)
		}
		relay(ctx, replayed, network, address, d.upstream)
		return
	}
	secure := tls.Server(replayed, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*s.certificate}, NextProtos: []string{"http/1.1"}})
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := secure.HandshakeContext(ctx); err != nil {
		// Once ServerHello/certificate bytes have been sent, TLS cannot switch
		// peers on this connection. Future connections bypass for a minute.
		m.bypassUntil.Store(time.Now().Add(time.Minute).UnixNano())
		m.stats.add("tls_handshake_errors", 1)
		m.warnf("image cache: event=tls_handshake_failed reason=%s error_type=%T; bypassing new connections for 1m", errorReason(err), err)
		return
	}
	conn.SetDeadline(time.Time{})
	d.serveHTTP(ctx, secure, network, address)
}

func supportsHTTP1(protos []string) bool {
	if len(protos) == 0 {
		return true
	}
	for _, p := range protos {
		if p == "http/1.1" {
			return true
		}
	}
	return false
}

func relay(ctx context.Context, client net.Conn, network, address string, dial DialFunc) {
	up, err := dial(ctx, network, address)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, client); done <- struct{}{} }()
	go func() { io.Copy(client, up); done <- struct{}{} }()
	<-done
	client.Close()
	up.Close()
	<-done
}

type singleListener struct {
	conn     net.Conn
	accepted bool
	done     chan struct{}
	once     sync.Once
}

func (l *singleListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return &notifyConn{Conn: l.conn, close: l.Close}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *singleListener) Close() error {
	l.once.Do(func() { l.conn.Close(); close(l.done) })
	return nil
}
func (l *singleListener) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyConn struct {
	net.Conn
	close func() error
}

func (c *notifyConn) Close() error { return c.close() }
