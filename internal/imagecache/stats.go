package imagecache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Counters cover one Manager lifetime. A restart starts a new measurement
// window; retained image files are independent of these operational counters.
type statsCounters struct {
	Hits                   uint64 `json:"hits"`
	Misses                 uint64 `json:"misses"`
	MissConnections        uint64 `json:"miss_connections"`
	MissReusedConnections  uint64 `json:"miss_reused_connections"`
	BypassRequests         uint64 `json:"bypass_requests"`
	BypassConnections      uint64 `json:"bypass_connections"`
	TLSHandshakeErrors     uint64 `json:"tls_handshake_errors"`
	UpstreamRequests       uint64 `json:"upstream_requests"`
	UpstreamErrors         uint64 `json:"upstream_errors"`
	UpstreamCanceled       uint64 `json:"upstream_canceled"`
	UpstreamReadErrors     uint64 `json:"upstream_read_errors"`
	CacheWrites            uint64 `json:"cache_writes"`
	CacheQueued            uint64 `json:"cache_queued"`
	CacheMemorySkipped     uint64 `json:"cache_memory_skipped"`
	CacheQueueSkipped      uint64 `json:"cache_queue_skipped"`
	DuplicateWritesSkipped uint64 `json:"duplicate_writes_skipped"`
	CacheWriteErrors       uint64 `json:"cache_write_errors"`
	ResponseNotCacheable   uint64 `json:"response_not_cacheable"`
	IncompleteDownloads    uint64 `json:"incomplete_downloads"`
	CachedResponseBytes    uint64 `json:"cached_response_bytes"`
	UpstreamResponseBytes  uint64 `json:"upstream_response_bytes"`
}

type statsSnapshot struct {
	StartedAt    time.Time     `json:"started_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
	CacheLookups uint64        `json:"cache_lookups"`
	HitRate      float64       `json:"hit_rate"`
	Counters     statsCounters `json:"counters"`
}

type cacheStats struct {
	mu        sync.Mutex
	startedAt time.Time
	counters  statsCounters
}

func newCacheStats() *cacheStats {
	return &cacheStats{startedAt: time.Now().UTC()}
}

func (s *cacheStats) add(name string, delta uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "hits":
		s.counters.Hits += delta
	case "misses":
		s.counters.Misses += delta
	case "miss_connections":
		s.counters.MissConnections += delta
	case "miss_reused_connections":
		s.counters.MissConnections += delta
		s.counters.MissReusedConnections += delta
	case "bypass_requests":
		s.counters.BypassRequests += delta
	case "bypass_connections":
		s.counters.BypassConnections += delta
	case "tls_handshake_errors":
		s.counters.TLSHandshakeErrors += delta
	case "upstream_requests":
		s.counters.UpstreamRequests += delta
	case "upstream_errors":
		s.counters.UpstreamErrors += delta
	case "upstream_canceled":
		s.counters.UpstreamErrors += delta
		s.counters.UpstreamCanceled += delta
	case "upstream_read_errors":
		s.counters.UpstreamReadErrors += delta
	case "cache_writes":
		s.counters.CacheWrites += delta
	case "cache_queued":
		s.counters.CacheQueued += delta
	case "cache_memory_skipped":
		s.counters.CacheMemorySkipped += delta
	case "cache_queue_skipped":
		s.counters.CacheQueueSkipped += delta
	case "duplicate_writes_skipped":
		s.counters.DuplicateWritesSkipped += delta
	case "cache_write_errors":
		s.counters.CacheWriteErrors += delta
	case "response_not_cacheable":
		s.counters.ResponseNotCacheable += delta
	case "incomplete_downloads":
		s.counters.IncompleteDownloads += delta
	case "cached_response_bytes":
		s.counters.CachedResponseBytes += delta
	case "upstream_response_bytes":
		s.counters.UpstreamResponseBytes += delta
	}
}

func (s *cacheStats) snapshot() statsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := statsSnapshot{
		StartedAt: s.startedAt, UpdatedAt: time.Now().UTC(), Counters: s.counters,
		CacheLookups: s.counters.Hits + s.counters.Misses,
	}
	if result.CacheLookups != 0 {
		result.HitRate = float64(result.Counters.Hits) / float64(result.CacheLookups)
	}
	return result
}

// A reader always sees a complete JSON document. This best-effort snapshot
// does not need fsync: unlike image files it is recreated from live counters.
func writeStatsFile(path string, data any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".stats-")
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		_ = os.Remove(f.Name())
	}()
	encoder := json.NewEncoder(f)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(data); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
