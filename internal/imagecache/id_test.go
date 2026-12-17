package imagecache

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpaqueBlobIDsCacheIndependentlyAndSurviveRestart(t *testing.T) {
	m, _, _ := newTestManager(t)
	ids := []string{
		"a.same", "k3.same", "a.same.bg_cb", "k3.same.bg_cb",
		"future.same.new_suffix", "plain-id", "stats.json",
		"encoded%2Fsegment", strings.Repeat("x", 250),
	}
	calls := make(map[string]int)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		id := strings.TrimPrefix(r.URL.EscapedPath(), "/blobs/")
		calls[id]++
		return imageResponse("image for " + id), nil
	})}
	for _, id := range ids {
		for _, sig := range []string{"first", "second"} {
			if got := readResponse(t, rt, blobRequest(id, sig)); got != "image for "+id {
				t.Fatalf("mixed content for %q: %q", id, got)
			}
		}
		path := cachedFilePath(t, m.state.Load().store, id)
		if filepath.Base(path) != id {
			t.Fatalf("ID was rewritten: %q -> %q", id, path)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "image for "+id {
			t.Fatalf("wrong disk content for %q: %q %v", id, b, err)
		}
		if calls[id] != 1 {
			t.Fatalf("ID %q did not hit cache: upstream calls=%d", id, calls[id])
		}
	}
	m.Close()
	restarted := New(m.path, t.Logf, t.Logf)
	defer restarted.Close()
	if got := len(restarted.state.Load().store.index); got != len(ids) {
		t.Fatalf("restart indexed %d entries, want %d", got, len(ids))
	}
	rt.manager = restarted
	for _, id := range ids {
		if got := readResponse(t, rt, expiredBlobRequest(id)); got != "image for "+id {
			t.Fatalf("wrong content after restart for %q: %q", id, got)
		}
		if calls[id] != 1 {
			t.Fatalf("restart or expired signature caused download for %q", id)
		}
	}
}

func TestUnsafeBlobFilenamesBypassCache(t *testing.T) {
	for _, id := range []string{
		"", ".", "..", "../escape", "nested/file", "/absolute",
		".metadata", ".download-staging", ".stats-staging",
		strings.Repeat("x", 251),
	} {
		r := blobRequest("placeholder", "valid")
		r.URL.Path = "/blobs/" + id
		r.URL.RawPath = ""
		if _, reason := cacheDecision(r); reason != "invalid_blob_id" {
			t.Errorf("unsafe path %q was not rejected: %q", id, reason)
		}
	}
	// Disk scanning uses the same check; raw control characters and separators
	// must not enter the index even when files were created outside the proxy.
	for _, id := range []string{"a\\file", "a\x00file", "a\nfile", "a\tfile", "a file", "a\x7ffile"} {
		if validCacheID(id) {
			t.Errorf("unsafe filename accepted: %q", id)
		}
	}
}

func TestOpaqueIDScanLeavesRootAuxiliaryFilesAndCleansOrphans(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"stats.json", "operator-notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("keep me"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openStore(dir, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.index) != 0 {
		t.Fatal("auxiliary files were indexed as images")
	}
	s.expire(time.Now().Add(2 * time.Hour))
	for _, name := range []string{"stats.json", "operator-notes.txt"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != "keep me" {
			t.Fatalf("auxiliary file changed: %s: %q %v", name, b, err)
		}
	}
	const id = "future.image.new_suffix"
	storeImageAt(t, s, id, "image bytes", time.Now())
	path := cachedFilePath(t, s, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(dir, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.index) != 0 {
		t.Fatal("missing image or auxiliary file entered index")
	}
	if _, err := os.Stat(metadataPath(path)); !os.IsNotExist(err) {
		t.Fatalf("orphan metadata for new ID format was not cleaned: %v", err)
	}
}
