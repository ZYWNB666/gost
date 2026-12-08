package handler

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	xmetrics "github.com/go-gost/x/metrics"
)

func TestSharedCacheMetricsRegisterOnceAndRetireOnLastRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.yaml")
	if err := os.WriteFile(path, []byte("enabled: false\ndirectory: images\n"), 0600); err != nil {
		t.Fatal(err)
	}
	first, releaseFirst, err := acquire(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var firstOnce sync.Once
	defer firstOnce.Do(releaseFirst)
	second, releaseSecond, err := acquire(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var secondOnce sync.Once
	defer secondOnce.Do(releaseSecond)
	if first != second {
		t.Fatal("HTTP/SOCKS consumers did not share a manager")
	}
	count := func() int {
		t.Helper()
		families, err := xmetrics.Registry().Gather()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, family := range families {
			if family.GetName() != "gost_image_cache_hits_total" {
				continue
			}
			for _, metric := range family.Metric {
				for _, label := range metric.Label {
					if label.GetName() == "cache" && label.GetValue() == path {
						n++
					}
				}
			}
		}
		return n
	}
	if got := count(); got != 1 {
		t.Fatalf("shared manager exported %d copies, want one", got)
	}
	firstOnce.Do(releaseFirst)
	if got := count(); got != 1 {
		t.Fatalf("first consumer release removed shared metrics: %d", got)
	}
	secondOnce.Do(releaseSecond)
	if got := count(); got != 0 {
		t.Fatalf("last consumer release left %d stale series", got)
	}
}
