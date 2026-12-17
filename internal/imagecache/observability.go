package imagecache

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"time"
)

// Only the watcher writes snapshots; request handlers update memory counters.
// The mutex also makes explicit flushes safe during shutdown and tests.
func (m *Manager) flushStats() {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	s := m.state.Load()
	if s.config.Directory == "" {
		return
	}
	count := 0
	if s.store != nil {
		s.store.indexMu.RLock()
		count = len(s.store.index)
		s.store.indexMu.RUnlock()
	}
	reason := m.inactiveReason(s)
	bufferedBytes, pendingWrites := m.writer.usage()
	data := struct {
		statsSnapshot
		Enabled       bool     `json:"enabled"`
		Active        bool     `json:"active"`
		BypassReason  string   `json:"bypass_reason"`
		Directory     string   `json:"directory"`
		TTL           string   `json:"ttl"`
		PinnedHours   []string `json:"pinned_hours"`
		IndexedFiles  int      `json:"indexed_files"`
		MemoryLimit   int64    `json:"memory_limit_bytes"`
		BufferedBytes int64    `json:"buffered_bytes"`
		PendingWrites int      `json:"pending_writes"`
	}{
		statsSnapshot: m.stats.snapshot(), Enabled: s.config.Enabled, Active: reason == "", BypassReason: reason,
		Directory: s.config.Directory, TTL: s.config.TTL, PinnedHours: s.config.PinnedHours, IndexedFiles: count,
		MemoryLimit: s.config.MaxMemorySize, BufferedBytes: bufferedBytes, PendingWrites: pendingWrites,
	}
	path := filepath.Join(s.config.Directory, "stats.json")
	err := writeStatsFile(path, data)
	message := ""
	if err != nil {
		// PathError/LinkError include the random staging name. Deduplicate
		// by destination and root cause so a full disk does not spam logs.
		cause := err
		for errors.Unwrap(cause) != nil {
			cause = errors.Unwrap(cause)
		}
		message = path + ": " + cause.Error()
	}
	if message != m.statsError {
		if err != nil {
			m.warnf("image cache: event=stats_write_failed error=%v", err)
		} else {
			m.infof("image cache: event=stats_write_recovered")
		}
		m.statsError = message
	}
}

func (m *Manager) requestEvent(event, id, reason string, status int, size int64, elapsed time.Duration) {
	if !m.state.Load().config.LogRequests {
		return
	}
	if id == "" {
		id = "-"
	}
	if reason == "" {
		reason = "-"
	}
	m.infof("image cache: event=%s id=%s reason=%s status=%d bytes=%d duration_ms=%.3f", event, id, reason, status, size, float64(elapsed)/float64(time.Millisecond))
}

func (m *Manager) bypassConnection(reason string) {
	m.stats.add("bypass_connections", 1)
	m.requestEvent("bypass_connection", "", reason, 0, 0, 0)
}

// Do not print arbitrary transport errors: url.Error can contain signed URLs.
func errorReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "io_error"
}

type observedBody struct {
	io.ReadCloser
	manager  *Manager
	id       string
	hit      bool
	once     sync.Once
	timing   *responseTiming
	expected int64
	received int64
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.received += int64(n)
		if b.hit {
			b.manager.stats.add("cached_response_bytes", uint64(n))
		} else {
			b.manager.stats.add("upstream_response_bytes", uint64(n))
		}
	}
	if b.timing != nil && err == io.EOF && (b.expected < 0 || b.received == b.expected) {
		if b.hit {
			b.timing.result = "hit"
		} else {
			b.timing.result = "miss"
		}
	}
	if err != nil && err != io.EOF {
		b.once.Do(func() {
			if b.hit {
				b.manager.warnf("image cache: event=cache_read_error id=%s reason=%s error_type=%T", b.id, errorReason(err), err)
				return
			}
			b.manager.stats.add("upstream_read_errors", 1)
			b.manager.warnf("image cache: event=upstream_read_error id=%s reason=%s error_type=%T", b.id, errorReason(err), err)
		})
	}
	return n, err
}
