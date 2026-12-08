package imagecache

import (
	"path/filepath"

	xmetrics "github.com/go-gost/x/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

// A scrape observes the existing counters and current policy. It does not
// update counters, read stats.json, or touch image files.
type cacheMetricSnapshot struct {
	statsSnapshot
	state         *snapshot
	active        bool
	indexedFiles  int
	bufferedBytes int64
	pendingWrites int
}

type cacheMetricDefinition struct {
	name      string
	help      string
	valueType prometheus.ValueType
	value     func(cacheMetricSnapshot) float64
}

var cacheMetricDefinitions = []cacheMetricDefinition{
	{"hits_total", "Cache lookup hits since this cache manager started.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.Hits) }},
	{"misses_total", "Cache lookup misses since this cache manager started.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.Misses) }},
	{"lookups_total", "Cache lookup hits plus misses; excludes bypassed requests.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.CacheLookups) }},
	{"bypass_requests_total", "Decrypted requests forwarded without a cache lookup.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.BypassRequests) }},
	{"bypass_connections_total", "Recognized target connections using TLS pass-through.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.BypassConnections) }},
	{"tls_handshake_errors_total", "Client TLS handshake failures at the image cache proxy.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.TLSHandshakeErrors) }},
	{"upstream_requests_total", "Upstream HTTP requests, including cache misses and bypasses.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.UpstreamRequests) }},
	{"upstream_errors_total", "Failures obtaining upstream responses; HTTP error statuses are not counted as transport errors.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.UpstreamErrors) }},
	{"upstream_read_errors_total", "Failures reading upstream response bodies.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.UpstreamReadErrors) }},
	{"cache_writes_total", "New cache files successfully committed and indexed.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CacheWrites) }},
	{"cache_queued_total", "Complete responses accepted for asynchronous disk writing; not necessarily committed yet.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CacheQueued) }},
	{"cache_memory_skipped_total", "Responses not cached because the shared image buffer budget was unavailable.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CacheMemorySkipped) }},
	{"cache_queue_skipped_total", "Responses not cached because the disk write queue was full.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CacheQueueSkipped) }},
	{"duplicate_writes_skipped_total", "Duplicate downloads discarded because the ID already had a valid complete cache entry.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.DuplicateWritesSkipped) }},
	{"cache_write_errors_total", "Cache file write or commit failures.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CacheWriteErrors) }},
	{"response_not_cacheable_total", "Responses rejected by cache response rules or the file size limit.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.ResponseNotCacheable) }},
	{"incomplete_downloads_total", "Cache captures discarded because the response did not finish completely.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.IncompleteDownloads) }},
	{"cached_response_bytes_total", "Bytes read from cached response bodies for forwarding; not client-acknowledged bytes.", prometheus.CounterValue, func(s cacheMetricSnapshot) float64 { return float64(s.Counters.CachedResponseBytes) }},
	{"enabled", "Whether the image cache policy is enabled (1 or 0).", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return boolMetric(s.state.config.Enabled) }},
	{"active", "Whether the cache currently has a usable policy, store and certificate and is not in TLS cooldown (1 or 0).", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return boolMetric(s.active) }},
	{"indexed_files", "Number of entries currently held in the in-memory file index; not a fresh disk scan.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.indexedFiles) }},
	{"memory_limit_bytes", "Configured shared image payload buffer capacity limit; not a process RSS limit.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.state.config.MaxMemorySize) }},
	{"buffered_bytes", "Image buffer capacity held by active downloads, queued jobs and disk writers; excludes garbage awaiting GC.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.bufferedBytes) }},
	{"pending_writes", "Completed downloads queued or currently being written; excludes active downloads.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.pendingWrites) }},
	{"ttl_seconds", "Current local file retention duration in seconds.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return s.state.ttl.Seconds() }},
	{"max_file_size_bytes", "Current maximum cacheable image size in bytes.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.state.config.MaxFileSize) }},
	{"started_timestamp_seconds", "Unix timestamp when this cache manager started; changes after manager recreation.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return float64(s.StartedAt.UnixNano()) / 1e9 }},
	{"hit_ratio", "Cumulative hits divided by hits plus misses since this cache manager started; zero with no lookups.", prometheus.GaugeValue, func(s cacheMetricSnapshot) float64 { return s.HitRate }},
}

type cacheMetricsCollector struct {
	manager *Manager
	descs   []*prometheus.Desc
}

func (m *Manager) registerMetrics() *cacheMetricsCollector {
	path, err := filepath.Abs(m.path)
	if err != nil {
		m.warnf("image cache: metrics registration failed: %v", err)
		return nil
	}
	c := &cacheMetricsCollector{manager: m}
	// A policy identifies one shared Manager, even when both HTTP and SOCKS5
	// use it. Never label series by blob IDs, signed URLs or individual clients.
	labels := prometheus.Labels{"cache": path}
	for _, metric := range cacheMetricDefinitions {
		c.descs = append(c.descs, prometheus.NewDesc("gost_image_cache_"+metric.name, metric.help, nil, labels))
	}
	if err := xmetrics.Registry().Register(c); err != nil {
		m.warnf("image cache: metrics registration failed: %v", err)
		return nil
	}
	return c
}

func (m *Manager) unregisterMetrics() {
	if m.metrics != nil {
		xmetrics.Registry().Unregister(m.metrics)
	}
}

func (c *cacheMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range c.descs {
		ch <- desc
	}
}

func (c *cacheMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	m := c.manager
	s := cacheMetricSnapshot{statsSnapshot: m.stats.snapshot(), state: m.state.Load()}
	s.active = m.inactiveReason(s.state) == ""
	s.bufferedBytes, s.pendingWrites = m.writer.usage()
	if store := s.state.store; store != nil {
		store.indexMu.RLock()
		s.indexedFiles = len(store.index)
		store.indexMu.RUnlock()
	}
	// All shared locks have been released before writing to the scrape channel.
	for i, metric := range cacheMetricDefinitions {
		ch <- prometheus.MustNewConstMetric(c.descs[i], metric.valueType, metric.value(s))
	}
}

func boolMetric(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
