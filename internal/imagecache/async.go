package imagecache

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

const (
	cacheBufferChunk    = 32 << 10
	cacheWriteQueueSize = 64
	cacheWriteWorkers   = 2
)

// One budget covers active responses, queued jobs and workers. No file I/O or
// waiting for a queue slot is performed while a response is being forwarded.
type asyncWriter struct {
	manager *Manager
	mu      sync.Mutex
	used    int64
	pending int
	closed  bool
	jobs    chan *cacheWriteJob
	workers sync.WaitGroup
}

type cacheWriteJob struct {
	id               string
	store            *diskStore
	header           http.Header
	buffer           *memoryCapture
	started          time.Time
	downloadDuration time.Duration
	timings          *downloadTimings
}

func newAsyncWriter(m *Manager) *asyncWriter {
	w := &asyncWriter{manager: m, jobs: make(chan *cacheWriteJob, cacheWriteQueueSize)}
	for i := 0; i < cacheWriteWorkers; i++ {
		w.workers.Add(1)
		go func() {
			defer w.workers.Done()
			for job := range w.jobs {
				w.persist(job)
				job.buffer.release()
				w.mu.Lock()
				w.pending--
				w.mu.Unlock()
			}
		}()
	}
	return w
}

func (w *asyncWriter) reserve(n int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	limit := w.manager.state.Load().config.MaxMemorySize
	if w.closed || n > limit || w.used > limit-n {
		return false
	}
	w.used += n
	return true
}

func (w *asyncWriter) usage() (int64, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.used, w.pending
}

func (w *asyncWriter) enqueue(job *cacheWriteJob) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return "stopped"
	}
	select {
	case w.jobs <- job:
		w.pending++
		return ""
	default:
		return "queue_full"
	}
}

func (w *asyncWriter) close() {
	w.mu.Lock()
	w.closed = true
	close(w.jobs)
	w.mu.Unlock()
	w.workers.Wait()
}

func (w *asyncWriter) persist(job *cacheWriteJob) {
	m := w.manager
	allowed := func() bool {
		s := m.active()
		return s != nil && s.store == job.store && job.buffer.size <= s.config.MaxFileSize
	}
	if !allowed() {
		m.requestEvent("store_discarded", job.id, "policy_changed", 0, job.buffer.size, time.Since(job.started))
		return
	}
	c := job.store.capture(m.state.Load().config.MaxFileSize)
	defer c.discard()
	c.publishAllowed = allowed
	c.downloadDuration = job.downloadDuration
	c.timings = job.timings
	for _, chunk := range job.buffer.chunks {
		c.Write(chunk)
		if c.failed != nil {
			break
		}
	}
	err := c.commit(job.id, job.header)
	switch {
	case errors.Is(err, errPolicyChanged):
		m.requestEvent("store_discarded", job.id, "policy_changed", 0, job.buffer.size, time.Since(job.started))
	case errors.Is(err, errSizeLimit):
		m.stats.add("response_not_cacheable", 1)
		m.requestEvent("store_skipped", job.id, "size_limit", 200, job.buffer.size, time.Since(job.started))
	case errors.Is(err, errMetadataSizeLimit):
		m.stats.add("response_not_cacheable", 1)
		m.requestEvent("store_skipped", job.id, "metadata_size_limit", 200, job.buffer.size, time.Since(job.started))
	case err != nil:
		m.stats.add("cache_write_errors", 1)
		m.warnf("image cache: event=store_failed id=%s error=%v", job.id, err)
	case c.published:
		m.stats.add("cache_writes", 1)
		m.requestEvent("store", job.id, "", 200, job.buffer.size, time.Since(job.started))
	default:
		m.stats.add("duplicate_writes_skipped", 1)
		m.requestEvent("store_skipped", job.id, "duplicate", 200, job.buffer.size, time.Since(job.started))
	}
}

// Fixed-size chunks avoid buffer growth copying/reallocating an entire image.
// Budget is reserved for capacity, including unused space in the last chunk.
type memoryCapture struct {
	writer         *asyncWriter
	chunks         [][]byte
	max, expected  int64
	size, reserved int64
	reason         string
}

func (b *memoryCapture) write(p []byte) {
	if b.reason != "" {
		return
	}
	if int64(len(p)) > b.max-b.size {
		b.reason = "size_limit"
		b.release()
		return
	}
	for len(p) > 0 {
		last := len(b.chunks) - 1
		if last < 0 || len(b.chunks[last]) == cap(b.chunks[last]) {
			n := min(int64(cacheBufferChunk), b.max-b.size)
			if b.expected > b.size {
				n = min(n, b.expected-b.size)
			}
			if !b.writer.reserve(n) {
				b.reason = "memory_limit"
				b.release()
				return
			}
			b.reserved += n
			b.chunks = append(b.chunks, make([]byte, 0, int(n)))
			last++
		}
		chunk := b.chunks[last]
		n := min(len(p), cap(chunk)-len(chunk))
		b.chunks[last] = append(chunk, p[:n]...)
		b.size += int64(n)
		p = p[n:]
	}
}

func (b *memoryCapture) release() {
	b.chunks = nil
	b.writer.mu.Lock()
	b.writer.used -= b.reserved
	b.reserved = 0
	b.writer.mu.Unlock()
}
