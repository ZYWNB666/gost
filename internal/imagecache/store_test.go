package imagecache

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func midnightBoundary() (time.Time, time.Time) {
	now := time.Now().In(cacheTimeZone)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cacheTimeZone)
	return midnight.Add(-time.Second), midnight.Add(time.Second)
}

func storeImageAt(t *testing.T, s *diskStore, id, body string, stamp time.Time) {
	t.Helper()
	c := s.capture(1 << 20)
	c.Write([]byte(body))
	if err := c.commitWithClock(id, http.Header{"Content-Type": {"application/octet-stream"}}, func() time.Time { return stamp }); err != nil {
		t.Fatal(err)
	}
}

func TestHourlyRotationRestartAndExpiry(t *testing.T) {
	dir := t.TempDir()
	s, err := openStore(dir, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	before, after := midnightBoundary()
	storeImageAt(t, s, "a.before", "before midnight", before)
	storeImageAt(t, s, "a.after", "after midnight", after)
	for id, stamp := range map[string]time.Time{"a.before": before, "a.after": after} {
		expected := filepath.Join(dir, hourDirectory(stamp), id)
		if got := cachedFilePath(t, s, id); got != expected {
			t.Fatalf("image path: %s, want %s", got, expected)
		}
		if _, err := os.Stat(metadataPath(expected)); err != nil {
			t.Fatal(err)
		}
	}
	restarted, err := openStore(dir, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(restarted.index) != 2 {
		t.Fatal("restart lost an hour's index")
	}
	for id, want := range map[string]string{"a.before": "before midnight", "a.after": "after midnight"} {
		r, hit := restarted.lookup(id, 1<<20)
		if !hit {
			t.Fatalf("miss after restart: %s", id)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || string(body) != want {
			t.Fatalf("body: %q %v", body, err)
		}
	}
	// Expiration uses the individual completion time, not the hour's start.
	restarted.setRetention(time.Hour, nil)
	restarted.expire(before.Add(time.Hour))
	if _, err := os.Stat(filepath.Join(dir, hourDirectory(before))); !os.IsNotExist(err) {
		t.Fatalf("expired empty hour still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, hourDirectory(after), "a.after")); err != nil {
		t.Fatalf("newer image removed early: %v", err)
	}
	restarted.expire(after.Add(time.Hour))
	if _, err := os.Stat(filepath.Join(dir, hourDirectory(after))); !os.IsNotExist(err) {
		t.Fatalf("last expired hour still present: %v", err)
	}
}

func TestDuplicateAcrossHoursKeepsFirstCompleteImage(t *testing.T) {
	s, err := openStore(t.TempDir(), 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	before, after := midnightBoundary()
	storeImageAt(t, s, "a.shared", "first", before)
	path := cachedFilePath(t, s, "a.shared")
	storeImageAt(t, s, "a.shared", "late duplicate", after)
	if got := cachedFilePath(t, s, "a.shared"); got != path {
		t.Fatal("duplicate moved image to a new hour")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "first" {
		t.Fatalf("duplicate replaced content: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, hourDirectory(after), "a.shared")); !os.IsNotExist(err) {
		t.Fatal("duplicate was stored in a second hour")
	}
}

func TestConcurrentPublicationAcrossHours(t *testing.T) {
	s, err := openStore(t.TempDir(), 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	before, after := midnightBoundary()
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	start := make(chan struct{})
	for i := 1; i <= 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			stamp := before
			if i%2 == 1 {
				stamp = after
			}
			body := strings.Repeat(fmt.Sprintf("image-%d/", i), 1000)
			c := s.capture(1 << 20)
			c.downloadDuration = time.Duration(i) * time.Millisecond
			c.Write([]byte(body))
			header := make(http.Header)
			header.Set("ETag", fmt.Sprint(i))
			if err := c.commitWithClock("a.concurrent", header, func() time.Time { return stamp }); err != nil {
				errs <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	files, err := filepath.Glob(filepath.Join(s.dir, "*", "a.concurrent"))
	if err != nil || len(files) != 1 {
		t.Fatalf("duplicate image files: %v %v", files, err)
	}
	r, hit := s.lookup("a.concurrent", 1<<20)
	if !hit {
		t.Fatal("concurrent publication produced invalid metadata")
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	label := r.Header.Get("ETag")
	if err != nil || string(b) != strings.Repeat("image-"+label+"/", 1000) {
		t.Fatal("payload and metadata came from different downloads")
	}
	raw, err := os.ReadFile(metadataPath(files[0]))
	if err != nil {
		t.Fatal(err)
	}
	var meta fileMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(meta.DownloadDurationMS) != label {
		t.Fatalf("image %s published another download's duration: %v ms", label, meta.DownloadDurationMS)
	}
}

func TestLegacyFlatFilesRemainReadable(t *testing.T) {
	s, err := openStore(t.TempDir(), 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	storeImageAt(t, s, "a.legacy", "legacy image", time.Now())
	path := cachedFilePath(t, s, "a.legacy")
	legacy := filepath.Join(s.dir, "a.legacy")
	if err := os.MkdirAll(filepath.Join(s.dir, ".metadata"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, legacy); err != nil {
		t.Fatal(err)
	}
	// Older metadata has no download_duration_ms field.
	info, err := os.Stat(legacy)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"size":%d,"modified":%d,"header":{"Content-Type":["image/webp"]}}`, info.Size(), info.ModTime().UnixNano())
	if err := os.WriteFile(metadataPath(legacy), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	restarted, err := openStore(s.dir, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	r, hit := restarted.lookup("a.legacy", 1<<20)
	if !hit {
		t.Fatal("flat cache entry was not recovered")
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil || string(b) != "legacy image" || r.Header.Get("Content-Type") != "image/webp" {
		t.Fatalf("legacy payload: %q %v", b, err)
	}
}

func TestHourDirectoryUsesBeijingTime(t *testing.T) {
	utc := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	if got := hourDirectory(utc); got != "2026-12-04_00" {
		t.Fatal(got)
	}
	for _, name := range []string{"2026-12-04_24", "2026-02-30_01", "../2026-12-04_00", "2026-12-04"} {
		if isHourDirectory(name) {
			t.Fatalf("invalid hour accepted: %s", name)
		}
	}
}
