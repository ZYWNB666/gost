package imagecache

import (
	"crypto/tls"
	"net/http/httptrace"
	"sync"
	"time"
)

// These fields describe the download that produced a published file.
// Missing trace events are unknown, distinct from a measured zero duration.
type downloadTimings struct {
	Attempts            int      `json:"attempts"`
	RetryMS             float64  `json:"retry_ms,omitempty"`
	ConnectionReused    *bool    `json:"connection_reused"`
	ConnectionAcquireMS *float64 `json:"connection_acquire_ms"`
	DNSMS               *float64 `json:"dns_ms"`
	TCPConnectMS        *float64 `json:"tcp_connect_ms"`
	TLSHandshakeMS      *float64 `json:"tls_handshake_ms"`
	RequestWriteMS      *float64 `json:"request_write_ms"`
	WaitFirstByteMS     *float64 `json:"wait_first_byte_ms"`
	ResponseHeadersMS   *float64 `json:"response_headers_ms"`
	ResponseBodyMS      float64  `json:"response_body_ms"`
	TTFBMS              *float64 `json:"ttfb_ms"`
}

func milliseconds(d time.Duration) float64 {
	return float64(d.Round(time.Microsecond).Microseconds()) / 1000
}

func elapsedMS(start, end time.Time) *float64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return nil
	}
	ms := milliseconds(end.Sub(start))
	return &ms
}

// Transport can race an idle connection against a new dial. Callbacks may
// arrive concurrently or even after RoundTrip returns. Keep them request-local.
type downloadTrace struct {
	mu       sync.Mutex
	attempts int
	last     downloadAttempt
}

type downloadAttempt struct {
	retryAt, acquired, wrote, firstByte time.Time
	reused                              bool
	dns, tcp, tls                       dialPhase
}

type dialPhase struct {
	start, end time.Time
	ambiguous  bool
}

func (d *downloadTrace) begin(phase *dialPhase) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.last.acquired.IsZero() {
		return
	}
	// A dual-stack dial or custom chain may make several attempts. Do not
	// pair the start of one socket with the completion of another.
	if !phase.start.IsZero() {
		phase.ambiguous = true
		phase.end = time.Time{}
	}
	phase.start = time.Now()
}

func (d *downloadTrace) end(phase *dialPhase, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last.acquired.IsZero() && !phase.ambiguous && err == nil {
		phase.end = time.Now()
	}
}

func (d *downloadTrace) clientTrace(stats *cacheStats) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(string) {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.attempts++
			if d.attempts > 1 {
				d.last = downloadAttempt{retryAt: time.Now()}
			}
		},
		DNSStart:          func(httptrace.DNSStartInfo) { d.begin(&d.last.dns) },
		DNSDone:           func(info httptrace.DNSDoneInfo) { d.end(&d.last.dns, info.Err) },
		ConnectStart:      func(_, _ string) { d.begin(&d.last.tcp) },
		ConnectDone:       func(_, _ string, err error) { d.end(&d.last.tcp, err) },
		TLSHandshakeStart: func() { d.begin(&d.last.tls) },
		TLSHandshakeDone:  func(_ tls.ConnectionState, err error) { d.end(&d.last.tls, err) },
		GotConn: func(info httptrace.GotConnInfo) {
			d.mu.Lock()
			d.last.acquired = time.Now()
			d.last.reused = info.Reused
			d.mu.Unlock()
			if info.Reused {
				stats.add("miss_reused_connections", 1)
			} else {
				stats.add("miss_connections", 1)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			d.mu.Lock()
			defer d.mu.Unlock()
			if info.Err == nil {
				d.last.wrote = time.Now()
			}
		},
		GotFirstResponseByte: func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.last.firstByte = time.Now()
		},
	}
}

// Snapshot the last attempt. The total and TTFB include any previous attempt.
func (d *downloadTrace) snapshot(start, headers time.Time) *downloadTimings {
	d.mu.Lock()
	a, attempts := d.last, d.attempts
	d.mu.Unlock()
	t := &downloadTimings{
		Attempts:          attempts,
		TTFBMS:            elapsedMS(start, a.firstByte),
		RequestWriteMS:    elapsedMS(a.acquired, a.wrote),
		WaitFirstByteMS:   elapsedMS(a.wrote, a.firstByte),
		ResponseHeadersMS: elapsedMS(a.firstByte, headers),
	}
	if !a.retryAt.IsZero() {
		t.RetryMS = milliseconds(a.retryAt.Sub(start))
		start = a.retryAt
	}
	if !a.acquired.IsZero() {
		reused := a.reused
		t.ConnectionReused = &reused
		t.ConnectionAcquireMS = elapsedMS(start, a.acquired)
		if !reused {
			t.DNSMS = elapsedMS(a.dns.start, a.dns.end)
			t.TCPConnectMS = elapsedMS(a.tcp.start, a.tcp.end)
			t.TLSHandshakeMS = elapsedMS(a.tls.start, a.tls.end)
		}
	}
	return t
}
