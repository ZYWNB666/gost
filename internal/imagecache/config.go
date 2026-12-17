// Package imagecache implements the opt-in disk cache for Moonshot blob images.
package imagecache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

const Host = "blobproxy.moonshot.cn"

const (
	reloadInterval             = 2 * time.Second
	defaultMaxFileSize   int64 = 32 << 20
	defaultMaxMemorySize int64 = 256 << 20
)

// Config lives in a separate file so changing cache policy does not restart
// GOST listeners or interrupt established proxy connections.
type Config struct {
	Enabled                  bool        `yaml:"enabled"`
	Directory                string      `yaml:"directory"`
	TTL                      string      `yaml:"ttl"`
	PinnedHours              pinnedHours `yaml:"pinnedHours,omitempty"`
	CACertFile               string      `yaml:"caCertFile"`
	CAKeyFile                string      `yaml:"caKeyFile"`
	MaxFileSize              int64       `yaml:"maxFileSize"`
	MaxMemorySize            int64       `yaml:"maxMemorySize,omitempty"`
	StatsInterval            string      `yaml:"statsInterval"`
	LogRequests              bool        `yaml:"logRequests"`
	ShareUpstreamConnections bool        `yaml:"shareUpstreamConnections"`
}

type pinnedHours []string

// Check the raw sequence so a null entry cannot silently disappear and
// accidentally release a previously protected hour on reload.
func (hours *pinnedHours) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("image cache pinnedHours must be a list of hour directory names")
	}
	names := make([]string, len(node.Content))
	for i, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" || !isHourDirectory(item.Value) {
			return fmt.Errorf("invalid image cache pinnedHours[%d]: expected an exact hour such as 2026-12-16_16", i)
		}
		names[i] = item.Value
	}
	slices.Sort(names)
	*hours = slices.Compact(names)
	return nil
}

type snapshot struct {
	config        Config
	ttl           time.Duration
	store         *diskStore
	certificate   *tls.Certificate
	certHash      [32]byte
	notAfter      time.Time
	statsInterval time.Duration
}

// Manager owns the live policy and directory index.
// Its lifetime is a service's lifetime, not an individual client's lifetime.
type Manager struct {
	path        string
	infof       func(string, ...any)
	warnf       func(string, ...any)
	stats       *cacheStats
	statsMu     sync.Mutex
	statsError  string
	state       atomic.Pointer[snapshot]
	bypassUntil atomic.Int64
	reloadMu    sync.Mutex
	lastError   string
	cancel      context.CancelFunc
	ctx         context.Context
	done        chan struct{}
	closeOnce   sync.Once
	writer      *asyncWriter
	metrics     *cacheMetricsCollector
}

// New starts in pass-through mode when the configuration, cache directory or
// CA is unavailable. Polling continues so repairing them needs no restart.
func New(path string, infof, warnf func(string, ...any)) *Manager {
	if infof == nil {
		infof = func(string, ...any) {}
	}
	if warnf == nil {
		warnf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{path: path, infof: infof, warnf: warnf, stats: newCacheStats(), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	m.state.Store(&snapshot{statsInterval: 5 * time.Second})
	m.reload()
	m.writer = newAsyncWriter(m)
	m.metrics = m.registerMetrics()
	m.flushStats()
	go m.watch(ctx)
	return m
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		// Stop accepting jobs, drain completed downloads, then stop the watcher.
		m.writer.close()
		m.cancel()
		<-m.done
		m.unregisterMetrics()
	})
	return nil
}

func readConfig(path string) (Config, time.Duration, error) {
	c := Config{Directory: "/images", TTL: "24h", PinnedHours: pinnedHours{}, MaxFileSize: defaultMaxFileSize, MaxMemorySize: defaultMaxMemorySize,
		StatsInterval: "5s", LogRequests: true, ShareUpstreamConnections: true}
	f, err := os.Open(path)
	if err != nil {
		return c, 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return c, 0, err
	}
	if len(b) > 64<<10 {
		return c, 0, fmt.Errorf("image cache config exceeds 64 KiB")
	}
	// yaml.v3 silently keeps scalar defaults for explicit nulls and can
	// truncate floats into integers. Reject these before applying defaults.
	var fields map[string]any
	if err := yaml.Unmarshal(b, &fields); err != nil {
		return c, 0, err
	}
	if len(fields) == 0 {
		return c, 0, fmt.Errorf("image cache config must be a nonempty mapping")
	}
	for name, v := range fields {
		if v == nil {
			return c, 0, fmt.Errorf("image cache %s cannot be null", name)
		}
		switch name {
		case "maxFileSize", "maxMemorySize":
			switch v.(type) {
			case int, int64, uint64:
			default:
				return c, 0, fmt.Errorf("image cache %s must be an integer", name)
			}
		case "directory", "caCertFile", "caKeyFile":
			if _, ok := v.(string); !ok {
				return c, 0, fmt.Errorf("image cache %s must be a string", name)
			}
		}
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return c, 0, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return c, 0, fmt.Errorf("image cache config must contain one YAML document")
	}
	ttl, err := time.ParseDuration(c.TTL)
	if err != nil || ttl <= 0 {
		return c, 0, fmt.Errorf("image cache ttl must be a positive duration, e.g. 24h")
	}
	if c.Directory == "" || c.MaxFileSize <= 0 {
		return c, 0, fmt.Errorf("image cache requires a directory and positive maxFileSize")
	}
	if c.MaxMemorySize <= 0 {
		return c, 0, fmt.Errorf("image cache maxMemorySize must be positive")
	}
	if c.StatsInterval == "" {
		c.StatsInterval = "5s"
	}
	if interval, err := time.ParseDuration(c.StatsInterval); err != nil || interval < time.Second {
		return c, 0, fmt.Errorf("image cache statsInterval must be at least 1s")
	}
	base := filepath.Dir(path)
	for _, p := range []*string{&c.Directory, &c.CACertFile, &c.CAKeyFile} {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(base, *p)
		}
	}
	return c, ttl, nil
}

func (m *Manager) report(err error) {
	message := ""
	if err != nil {
		message = err.Error()
	}
	if message != m.lastError {
		if message != "" {
			m.warnf("image cache: %s", message)
		}
		m.lastError = message
	}
}

func (m *Manager) reload() {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	cfg, ttl, err := readConfig(m.path)
	if err != nil {
		// A partially-written or malformed update never replaces a good policy.
		m.report(fmt.Errorf("keeping last valid policy: %w", err))
		return
	}
	old := m.state.Load()
	next := &snapshot{config: cfg, ttl: ttl}
	next.statsInterval, _ = time.ParseDuration(cfg.StatsInterval)
	if old.store != nil && old.config.Directory == cfg.Directory {
		next.store = old.store
	} else {
		next.store, err = openStore(cfg.Directory, ttl, cfg.PinnedHours...)
		if err == nil {
			m.infof("image cache: indexed %d files in %s", len(next.store.index), cfg.Directory)
		}
	}
	var healthErr error
	if err != nil {
		healthErr = fmt.Errorf("disk unavailable, using pass-through: %w", err)
	}
	if cfg.Enabled {
		certPEM, certErr := os.ReadFile(cfg.CACertFile)
		keyPEM, keyErr := os.ReadFile(cfg.CAKeyFile)
		if certErr != nil || keyErr != nil {
			healthErr = fmt.Errorf("CA files unavailable, using pass-through")
		} else {
			next.certHash = sha256.Sum256(append(append([]byte{}, certPEM...), keyPEM...))
			if old.certificate != nil && old.certHash == next.certHash && time.Until(old.notAfter) > 10*time.Minute {
				next.certificate, next.notAfter = old.certificate, old.notAfter
			} else {
				next.certificate, next.notAfter, err = makeCertificate(certPEM, keyPEM, time.Now())
				if err != nil {
					healthErr = fmt.Errorf("CA unusable, using pass-through: %w", err)
				}
			}
		}
	}
	if next.store != nil && next.store == old.store && (ttl != old.ttl || !slices.Equal(cfg.PinnedHours, old.config.PinnedHours)) {
		next.store.setRetention(ttl, cfg.PinnedHours)
	}
	m.state.Store(next)
	if next.certHash != old.certHash {
		m.bypassUntil.Store(0)
	}
	if !reflect.DeepEqual(cfg, old.config) {
		m.infof("image cache: policy loaded enabled=%t ttl=%s directory=%s statsInterval=%s logRequests=%t maxMemorySize=%d shareUpstreamConnections=%t pinnedHours=%v",
			cfg.Enabled, ttl, cfg.Directory, cfg.StatsInterval, cfg.LogRequests, cfg.MaxMemorySize, cfg.ShareUpstreamConnections, cfg.PinnedHours)
	}
	m.report(healthErr)
}

func (m *Manager) watch(ctx context.Context) {
	defer close(m.done)
	reload := time.NewTicker(reloadInterval)
	cleanup := time.NewTicker(time.Minute)
	interval := m.state.Load().statsInterval
	statsTimer := time.NewTimer(interval)
	defer reload.Stop()
	defer cleanup.Stop()
	defer statsTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			m.flushStats()
			return
		case <-reload.C:
			m.reload()
			if next := m.state.Load().statsInterval; next != interval {
				interval = next
				statsTimer.Reset(interval)
			}
		case <-statsTimer.C:
			m.flushStats()
			statsTimer.Reset(interval)
		case <-cleanup.C:
			s := m.state.Load()
			if s.store != nil {
				s.store.expire(time.Now())
			}
		}
	}
}

func (m *Manager) active() *snapshot {
	s := m.state.Load()
	if m.inactiveReason(s) != "" {
		return nil
	}
	return s
}

func (m *Manager) inactiveReason(s *snapshot) string {
	now := time.Now()
	switch {
	case m.ctx.Err() != nil:
		return "stopped"
	case !s.config.Enabled:
		return "disabled"
	case s.store == nil:
		return "disk_unavailable"
	case s.certificate == nil:
		return "ca_unavailable"
	case now.Before(s.certificate.Leaf.NotBefore) || !now.Add(time.Minute).Before(s.notAfter):
		return "certificate_validity"
	case now.UnixNano() < m.bypassUntil.Load():
		return "tls_cooldown"
	default:
		return ""
	}
}
