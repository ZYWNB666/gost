package imagecache

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPinnedHoursReloadRestartAndUnpin(t *testing.T) {
	m, cfg, logs := newObservedManager(t)
	s := m.state.Load().store
	stamp := time.Now().Truncate(time.Hour).Add(-72 * time.Hour)
	hour := hourDirectory(stamp)
	empty := hourDirectory(stamp.Add(time.Hour))
	storeImageAt(t, s, "a.keep", "keep", stamp)
	storeImageAt(t, s, "a.neighbor", "neighbor", stamp.Add(-time.Hour))
	path := cachedFilePath(t, s, "a.keep")
	cfg.PinnedHours = []string{empty, hour, hour}
	writeConfig(t, m.path, cfg)
	m.reload()
	if m.state.Load().store != s {
		t.Fatal("updating pinnedHours rebuilt the store")
	}
	if info, _ := logs.read(); !strings.Contains(info, "pinnedHours=["+hour+" "+empty+"]") {
		t.Fatalf("missing normalized hour list in policy log: %s", info)
	}
	// A malformed replacement must not unpin the hour or change the TTL.
	invalid := cfg
	invalid.PinnedHours = []string{empty, "../" + hour}
	invalid.TTL = "1s"
	writeConfig(t, m.path, invalid)
	m.reload()
	if _, warn := logs.read(); !strings.Contains(warn, "keeping last valid policy") || m.state.Load().ttl != 24*time.Hour {
		t.Fatalf("invalid reload did not retain the previous policy: %s", warn)
	}
	s.expire(time.Now())
	if _, reason := s.lookupReason("a.neighbor", cfg.MaxFileSize); reason != "not_found" {
		t.Fatalf("neighboring hour was not cleaned: %q", reason)
	}
	checkHit := func(s *diskStore) {
		t.Helper()
		r, reason := s.lookupReason("a.keep", cfg.MaxFileSize)
		if reason != "" {
			t.Fatalf("pinned lookup: %s", reason)
		}
		defer r.Body.Close()
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != "keep" {
			t.Fatalf("pinned body: %q %v", body, err)
		}
	}
	checkHit(s)
	m.Close()
	emptyPath := filepath.Join(cfg.Directory, empty)
	if err := os.Mkdir(emptyPath, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, m.path, cfg)
	restarted := New(m.path, t.Logf, t.Logf)
	defer restarted.Close()
	s = restarted.state.Load().store
	s.expire(time.Now())
	checkHit(s)
	if _, err := os.Stat(emptyPath); err != nil {
		t.Fatalf("empty pinned hour was pruned: %v", err)
	}
	cfg.PinnedHours = nil
	writeConfig(t, m.path, cfg)
	restarted.reload()
	if _, reason := s.lookupReason("a.keep", cfg.MaxFileSize); reason != "expired" {
		t.Fatalf("original TTL did not apply after unpin: %q", reason)
	}
	s.expire(time.Now())
	for _, p := range []string{path, metadataPath(path), filepath.Dir(path), emptyPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected removal after unpin: %s (%v)", p, err)
		}
	}
}

func TestPinnedHoursDuplicateRecovery(t *testing.T) {
	stamp := time.Now().Truncate(time.Hour).Add(-72 * time.Hour)
	old, newer := hourDirectory(stamp), hourDirectory(stamp.Add(time.Hour))
	for _, tc := range []struct {
		name string
		pins []string
		want string
	}{
		{"neither", nil, newer},
		{"older", []string{old}, old},
		{"newer", []string{newer}, newer},
		{"both", []string{old, newer}, newer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// Separate indexes model a manual migration that left two copies.
			a, err := openStore(dir, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			b, err := openStore(dir, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			const id = "a.duplicate"
			storeImageAt(t, a, id, "image", stamp)
			storeImageAt(t, b, id, "image", stamp.Add(time.Hour))
			s, err := openStore(dir, 24*time.Hour, tc.pins...)
			if err != nil {
				t.Fatal(err)
			}
			if got := cachedFilePath(t, s, id); got != filepath.Join(dir, tc.want, id) {
				t.Fatalf("selected %q, want hour %s", got, tc.want)
			}
			for _, hour := range []string{old, newer} {
				path := filepath.Join(dir, hour, id)
				for _, p := range []string{path, metadataPath(path)} {
					_, err := os.Stat(p)
					if hour == old && len(tc.pins) == 0 {
						if !os.IsNotExist(err) {
							t.Fatalf("unprotected duplicate still exists: %s", p)
						}
					} else if err != nil {
						t.Fatalf("lost retained copy: %v", err)
					}
				}
			}
		})
	}
}

func TestPinnedHoursDoNotBypassFileChecks(t *testing.T) {
	stamp := time.Now().Add(-72 * time.Hour)
	s, err := openStore(t.TempDir(), 24*time.Hour, hourDirectory(stamp))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"missing", "changed", "corrupt", "large"} {
		storeImageAt(t, s, id, "image", stamp)
	}
	if err := os.Remove(s.index["missing"].path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.index["changed"].path, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metadataPath(s.index["corrupt"].path), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		limit int64
		want  string
	}{
		{"missing", 100, "file_changed_or_unavailable"},
		{"changed", 100, "file_changed_or_unavailable"},
		{"corrupt", 100, "metadata_invalid"},
		{"large", 1, "size_limit"},
	} {
		if _, reason := s.lookupReason(tc.id, tc.limit); reason != tc.want {
			t.Errorf("%s: got %q, want %q", tc.id, reason, tc.want)
		}
	}
}

func TestPinnedHoursConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	for _, value := range []string{
		"[]", "null", "[null]", "2026-12-16_16", "['']",
		"[2026-12-16_24]", "[2026-02-29_00]", "[2026-12-16_1]",
		"[/2026-12-16_16]", "[2026-12-16_16/..]", "['2026-12-16_16 ']",
	} {
		if err := os.WriteFile(path, []byte("pinnedHours: "+value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readConfig(path); (err == nil) != (value == "[]") {
			t.Errorf("pinnedHours: %s, err=%v", value, err)
		}
	}
}

// Simulate a lookup paused after selecting the store, before taking its lock.
type reloadBeforeLookup struct {
	context.Context
	reload func()
}

func (c reloadBeforeLookup) Value(key any) any {
	if _, ok := key.(responseTimingKey); ok {
		c.reload()
	}
	return c.Context.Value(key)
}

func TestReloadDoesNotMixOldTTLWithNewPins(t *testing.T) {
	m, cfg, _ := newObservedManager(t)
	stamp := time.Now().Add(-48 * time.Hour)
	cfg.PinnedHours = []string{hourDirectory(stamp)}
	writeConfig(t, m.path, cfg)
	m.reload()
	storeImageAt(t, m.state.Load().store, "a.retained", "keep", stamp)
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("both policies retain the image, unexpected upstream request")
		return nil, io.EOF
	})}
	req := blobRequest("a.retained", "one")
	req = req.WithContext(reloadBeforeLookup{req.Context(), func() {
		cfg.PinnedHours = nil
		cfg.TTL = "72h"
		writeConfig(t, m.path, cfg)
		m.reload()
	}})
	if readResponse(t, rt, req) != "keep" || m.state.Load().ttl != 72*time.Hour {
		t.Fatal("failed to retain the image across the policy change")
	}
}

func TestInvalidPolicyCannotResetRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	for _, bad := range []string{"---", "null", "{}", "ttl: null", "enabled:", "directory: false", "maxFileSize: 10.9", "maxMemorySize: 23.5", "ttl: 2h\npinndHours: []"} {
		if err := os.WriteFile(path, []byte(bad+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readConfig(path); err == nil {
			t.Errorf("accepted invalid config %q", bad)
		}
	}
}

func TestPinnedDuplicateFollowsRetentionUpdates(t *testing.T) {
	dir := t.TempDir()
	stamp := time.Now().Add(-72 * time.Hour)
	old, recent := hourDirectory(stamp), hourDirectory(stamp.Add(time.Hour))
	const id = "a.duplicate"
	var stores []*diskStore
	for range 2 {
		s, err := openStore(dir, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		stores = append(stores, s)
	}
	storeImageAt(t, stores[0], id, "image", stamp)
	storeImageAt(t, stores[1], id, "image", stamp.Add(time.Hour))
	s, err := openStore(dir, 24*time.Hour, old, recent)
	if err != nil {
		t.Fatal(err)
	}
	s.setRetention(24*time.Hour, []string{old})
	s.expire(time.Now())
	if resp, reason := s.lookupReason(id, 100); reason != "" {
		t.Errorf("lost still-pinned copy after unpinning recent hour: %s", reason)
	} else {
		resp.Body.Close()
	}
	if _, err := os.Stat(filepath.Join(dir, recent)); !os.IsNotExist(err) {
		t.Error("expired duplicate was left behind")
	}
	s.setRetention(24*time.Hour, nil)
	s.expire(time.Now())
	if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
		t.Error("unpinning left an untracked expired duplicate")
	}
}

func TestLowerFileLimitCannotReplacePinnedImage(t *testing.T) {
	stamp := time.Now().Add(-48 * time.Hour)
	s, err := openStore(t.TempDir(), time.Hour, hourDirectory(stamp))
	if err != nil {
		t.Fatal(err)
	}
	const id = "a.pinned"
	storeImageAt(t, s, id, "original", stamp)
	path := cachedFilePath(t, s, id)
	c := s.capture(4)
	c.Write([]byte("tiny"))
	if err := c.commit(id, nil); err != nil {
		t.Fatal(err)
	}
	if c.published || cachedFilePath(t, s, id) != path {
		t.Fatal("smaller response replaced the protected copy")
	}
}
