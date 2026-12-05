package imagecache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStatsSnapshotCountsAndRate(t *testing.T) {
	s := newCacheStats()
	if got := s.snapshot(); got.HitRate != 0 || got.CacheLookups != 0 {
		t.Fatalf("empty measurement window: %+v", got)
	}
	s.add("hits", 3)
	s.add("misses", 1)
	s.add("bypass_requests", 20)
	s.add("bypass_connections", 6)
	s.add("tls_handshake_errors", 7)
	s.add("upstream_requests", 21)
	s.add("upstream_errors", 2)
	s.add("upstream_read_errors", 1)
	s.add("cache_writes", 5)
	s.add("duplicate_writes_skipped", 4)
	s.add("cache_write_errors", 3)
	s.add("response_not_cacheable", 2)
	s.add("incomplete_downloads", 1)
	s.add("cached_response_bytes", 38062)
	got := s.snapshot()
	if got.HitRate != 0.75 || got.CacheLookups != 4 {
		t.Fatalf("bypasses affected hit rate: %+v", got)
	}
	want := statsCounters{Hits: 3, Misses: 1, BypassRequests: 20, BypassConnections: 6, TLSHandshakeErrors: 7, UpstreamRequests: 21,
		UpstreamErrors: 2, UpstreamReadErrors: 1, CacheWrites: 5, DuplicateWritesSkipped: 4,
		CacheWriteErrors: 3, ResponseNotCacheable: 2, IncompleteDownloads: 1, CachedResponseBytes: 38062}
	if got.Counters != want {
		t.Fatalf("counter mismatch: %+v", got.Counters)
	}
	if got.StartedAt.Location() != time.UTC || got.UpdatedAt.Location() != time.UTC || got.UpdatedAt.Before(got.StartedAt) {
		t.Fatalf("invalid snapshot times: %+v", got)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var restored statsSnapshot
	if err := json.Unmarshal(data, &restored); err != nil || restored.Counters != want || restored.HitRate != got.HitRate {
		t.Fatalf("JSON snapshot changed counters: %+v %v", restored, err)
	}
	if reset := newCacheStats().snapshot(); reset.CacheLookups != 0 || reset.Counters != (statsCounters{}) {
		t.Fatal("new manager inherited previous counters")
	}
}

func TestStatsConcurrentSnapshotsStayConsistent(t *testing.T) {
	s := newCacheStats()
	var writers sync.WaitGroup
	for range 8 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for range 1000 {
				s.add("hits", 1)
				s.add("misses", 1)
			}
		}()
	}
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()
	for {
		got := s.snapshot()
		if got.CacheLookups != got.Counters.Hits+got.Counters.Misses {
			t.Fatal("snapshot combined counters from different moments")
		}
		if got.CacheLookups > 0 && got.HitRate != float64(got.Counters.Hits)/float64(got.CacheLookups) {
			t.Fatal("snapshot rate disagrees with counters")
		}
		select {
		case <-done:
			got = s.snapshot()
			if got.Counters.Hits != 8000 || got.Counters.Misses != 8000 || got.HitRate != 0.5 {
				t.Fatalf("lost concurrent updates: %+v", got)
			}
			return
		default:
		}
	}
}

func TestStatsFileAtomicReplacement(t *testing.T) {
	type document struct {
		Generation int    `json:"generation"`
		Payload    string `json:"payload"`
	}
	path := filepath.Join(t.TempDir(), "nested", "stats.json")
	doc := func(i int) document { return document{i, strings.Repeat(fmt.Sprint(i), 2000)} }
	if err := writeStatsFile(path, doc(0)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("stats must be private to the service user")
	}
	done := make(chan struct{})
	writerError := make(chan error, 1)
	go func() {
		defer close(done)
		for i := 1; i <= 100; i++ {
			if err := writeStatsFile(path, doc(i)); err != nil {
				writerError <- err
				return
			}
		}
	}()
	for {
		data, err := os.ReadFile(path)
		if err != nil {
			<-done
			t.Fatal(err)
		}
		var got document
		if err := json.Unmarshal(data, &got); err != nil || got != doc(got.Generation) {
			<-done
			t.Fatalf("observed a partial stats document: %v", err)
		}
		select {
		case <-done:
			select {
			case err := <-writerError:
				t.Fatal(err)
			default:
			}
			return
		default:
		}
	}
}

func TestStatsFileFailurePreservesPreviousSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.json")
	if err := writeStatsFile(path, map[string]int{"hits": 9}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStatsFile(path, make(chan int)); err == nil {
		t.Fatal("encoding failure was not returned")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatalf("failed update damaged prior snapshot: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "stats.json" {
		t.Fatalf("failed update left a staging file: %v %v", entries, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "destination-directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeStatsFile(filepath.Join(dir, "destination-directory"), map[string]int{"hits": 10}); err == nil {
		t.Fatal("rename failure was not returned")
	}
	staging, err := filepath.Glob(filepath.Join(dir, ".stats-*"))
	if err != nil || len(staging) != 0 {
		t.Fatalf("rename failure left staging files: %v %v", staging, err)
	}
}
