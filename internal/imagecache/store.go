package imagecache

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// IDs are opaque, escaped URL path segments, not a provider-specific format.
// Reserve dot-prefixed names for staging/metadata and leave room for the
// metadata's ".json" suffix within Linux's 255-byte filename limit.
func validCacheID(id string) bool {
	if !filepath.IsLocal(id) || len(id) > 250 || strings.HasPrefix(id, ".") {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] == 0x7f || id[i] == '/' || id[i] == '\\' {
			return false
		}
	}
	return true
}

var errSizeLimit = errors.New("image exceeds maxFileSize")
var errPolicyChanged = errors.New("cache policy changed before publication")

const hourLayout = "2006-01-02_15"

// Use Beijing time even when the host runs in UTC or has no zoneinfo package.
var cacheTimeZone = time.FixedZone("UTC+08:00", 8*60*60)

func hourDirectory(now time.Time) string { return now.In(cacheTimeZone).Format(hourLayout) }

func isHourDirectory(name string) bool {
	t, err := time.ParseInLocation(hourLayout, name, cacheTimeZone)
	return err == nil && t.Format(hourLayout) == name
}

type fileEntry struct {
	path     string
	size     int64
	modified time.Time
}
type fileMetadata struct {
	Size     int64       `json:"size"`
	Modified int64       `json:"modified"`
	Header   http.Header `json:"header"`
}

type diskStore struct {
	dir string
	// mu serializes filesystem publication and lookup. indexMu is held only
	// for in-memory changes, so unknown IDs never wait for background disk I/O.
	mu      sync.Mutex
	indexMu sync.RWMutex
	index   map[string]fileEntry
	hours   map[string]struct{}
}

func openStore(dir string) (*diskStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &diskStore{dir: dir, index: make(map[string]fileEntry), hours: make(map[string]struct{})}
	if err := s.scanDirectory(dir, true); err != nil {
		return nil, err
	}
	s.pruneHoursLocked()
	return s, nil
}

func metadataPath(imagePath string) string {
	return filepath.Join(filepath.Dir(imagePath), ".metadata", filepath.Base(imagePath)+".json")
}

func removeFile(imagePath string) {
	_ = os.Remove(imagePath)
	_ = os.Remove(metadataPath(imagePath))
}

func (s *diskStore) scanDirectory(dir string, root bool) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Bounded directory batches avoid loading an extra copy of every name at
	// once. Startup reads file attributes only, never image contents.
	for {
		entries, err := d.ReadDir(1024)
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			if root && e.IsDir() && isHourDirectory(e.Name()) {
				s.hours[path] = struct{}{}
				if err := s.scanDirectory(path, false); err != nil {
					return err
				}
				continue
			}
			if (strings.HasPrefix(e.Name(), ".download-") || (root && strings.HasPrefix(e.Name(), ".stats-"))) && e.Type().IsRegular() {
				_ = os.Remove(filepath.Join(dir, e.Name()))
				continue
			}
			if !validCacheID(e.Name()) || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if root {
				// Flat legacy entries have metadata. Other root files, such as
				// stats.json, must not become cache entries or be expired.
				meta, err := os.Lstat(metadataPath(path))
				if err != nil || !meta.Mode().IsRegular() {
					continue
				}
			}
			info, statErr := e.Info()
			if statErr == nil && info.Mode().IsRegular() {
				if previous, ok := s.index[e.Name()]; ok {
					// Normally a blob has one file across all hours. Recover
					// duplicate copies deterministically after manual migration.
					if !info.ModTime().After(previous.modified) {
						removeFile(path)
						continue
					}
					removeFile(previous.path)
				}
				s.index[e.Name()] = fileEntry{path: path, size: info.Size(), modified: info.ModTime()}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	// This directory is owned by one process. Remove staging files left by a
	// crash and metadata for image files that no longer exist.
	metas, err := os.ReadDir(filepath.Join(dir, ".metadata"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range metas {
		id := strings.TrimSuffix(e.Name(), ".json")
		entry, exists := s.index[id]
		exists = exists && filepath.Dir(entry.path) == dir
		if e.Type().IsRegular() && (strings.HasPrefix(e.Name(), ".download-") || (validCacheID(id) && !exists)) {
			_ = os.Remove(filepath.Join(dir, ".metadata", e.Name()))
		}
	}
	return nil
}

func (s *diskStore) removeLocked(id string) {
	entry, ok := s.index[id]
	if !ok {
		return
	}
	s.indexMu.Lock()
	delete(s.index, id)
	s.indexMu.Unlock()
	removeFile(entry.path)
}

func (s *diskStore) pruneHoursLocked() {
	for dir := range s.hours {
		// Remove only empty directories, never an hour based on its name:
		// files can have different write times and TTL is hot-reloadable.
		_ = os.Remove(filepath.Join(dir, ".metadata"))
		if err := os.Remove(dir); err == nil || os.IsNotExist(err) {
			delete(s.hours, dir)
		}
	}
}

func (s *diskStore) expire(now time.Time, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.index {
		if !now.Before(e.modified.Add(ttl)) {
			s.removeLocked(id)
		}
	}
	s.pruneHoursLocked()
}

func (s *diskStore) lookup(id string, ttl time.Duration, maxSize int64) (*http.Response, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupLocked(id, ttl, maxSize)
}

func (s *diskStore) lookupLocked(id string, ttl time.Duration, maxSize int64) (*http.Response, bool) {
	r, reason := s.lookupLockedReason(id, ttl, maxSize)
	return r, reason == ""
}

func (s *diskStore) lookupReason(id string, ttl time.Duration, maxSize int64) (*http.Response, string) {
	// Unpublished images are absent from the index. Check that before taking
	// the filesystem lock; known entries still receive the full validation.
	s.indexMu.RLock()
	_, exists := s.index[id]
	s.indexMu.RUnlock()
	if !exists {
		return nil, "not_found"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupLockedReason(id, ttl, maxSize)
}

func (s *diskStore) lookupLockedReason(id string, ttl time.Duration, maxSize int64) (*http.Response, string) {
	e, ok := s.index[id]
	if !ok {
		return nil, "not_found"
	}
	if !time.Now().Before(e.modified.Add(ttl)) {
		s.removeLocked(id)
		return nil, "expired"
	}
	if e.size > maxSize {
		return nil, "size_limit"
	}
	path := e.path
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != e.size || !info.ModTime().Equal(e.modified) {
		s.removeLocked(id)
		return nil, "file_changed_or_unavailable"
	}
	metaFile, err := os.Open(metadataPath(path))
	if err != nil {
		s.removeLocked(id)
		return nil, "metadata_unavailable"
	}
	var meta fileMetadata
	err = json.NewDecoder(io.LimitReader(metaFile, 32<<10)).Decode(&meta)
	metaFile.Close()
	if err != nil || meta.Size != e.size || meta.Modified != e.modified.UnixNano() {
		s.removeLocked(id)
		return nil, "metadata_invalid"
	}
	f, err := os.Open(path)
	if err != nil {
		s.removeLocked(id)
		return nil, "file_unavailable"
	}
	return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1, Header: meta.Header.Clone(), Body: f, ContentLength: e.size}, ""
}

// capture is best effort: a disk error or size limit never stops forwarding.
// Only a complete response is committed under its public ID filename.
type capture struct {
	store          *diskStore
	file           *os.File
	size           int64
	max            int64
	failed         error
	published      bool
	publishAllowed func() bool
}

func (s *diskStore) capture(max int64) *capture {
	f, err := os.CreateTemp(s.dir, ".download-")
	return &capture{store: s, file: f, max: max, failed: err}
}

func (c *capture) Write(p []byte) (int, error) {
	if c.failed == nil {
		if c.size+int64(len(p)) > c.max {
			c.failed = errSizeLimit
		} else {
			var n int
			n, c.failed = c.file.Write(p)
			c.size += int64(n)
		}
	}
	return len(p), nil
}

func (c *capture) discard() {
	if c.file != nil {
		c.file.Close()
		_ = os.Remove(c.file.Name())
	}
}

func (c *capture) commit(id string, header http.Header, ttl time.Duration) error {
	return c.commitWithClock(id, header, ttl, time.Now)
}

func (c *capture) commitWithClock(id string, header http.Header, ttl time.Duration, clock func() time.Time) error {
	defer c.discard()
	if c.failed != nil {
		return c.failed
	}
	// Another request may already have published this immutable ID. Keep its
	// complete file and discard our private staging file without more fsyncs.
	if cached, ok := c.store.lookup(id, ttl, c.max); ok {
		cached.Body.Close()
		return nil
	}
	if err := c.file.Sync(); err != nil {
		return err
	}
	if err := c.file.Close(); err != nil {
		return err
	}
	// TTL starts when the complete file is committed, not when downloading
	// starts, and cache hits never refresh its modification time.
	now := clock()
	if err := os.Chtimes(c.file.Name(), now, now); err != nil {
		return err
	}
	info, err := os.Stat(c.file.Name())
	if err != nil {
		return err
	}
	meta := fileMetadata{Size: info.Size(), Modified: info.ModTime().UnixNano(), Header: header.Clone()}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	dir := filepath.Join(c.store.dir, hourDirectory(now))
	metaDir := filepath.Join(dir, ".metadata")
	// Directory cleanup uses this lock too. A metadata staging file keeps
	// the hour nonempty while the slow fsync runs outside the lock.
	c.store.mu.Lock()
	err = os.MkdirAll(metaDir, 0700)
	var mf *os.File
	if err == nil {
		c.store.hours[dir] = struct{}{}
		mf, err = os.CreateTemp(metaDir, ".download-")
	}
	c.store.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { mf.Close(); _ = os.Remove(mf.Name()) }()
	if _, err = mf.Write(data); err != nil {
		return err
	}
	if err = mf.Sync(); err != nil {
		return err
	}
	if err = mf.Close(); err != nil {
		return err
	}
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	// Recheck while holding the publication lock. Image rename, metadata
	// rename and index update are serialized with both readers and writers.
	// A reader can never combine one download's image with another's headers.
	if c.publishAllowed != nil && !c.publishAllowed() {
		return errPolicyChanged
	}
	if cached, ok := c.store.lookupLocked(id, ttl, c.max); ok {
		cached.Body.Close()
		return nil
	}
	imagePath := filepath.Join(dir, id)
	if err = os.Rename(c.file.Name(), imagePath); err != nil {
		return err
	}
	if err = os.Rename(mf.Name(), metadataPath(imagePath)); err != nil {
		removeFile(imagePath)
		return err
	}
	c.store.indexMu.Lock()
	c.store.index[id] = fileEntry{path: imagePath, size: info.Size(), modified: info.ModTime()}
	c.store.indexMu.Unlock()
	c.published = true
	return nil
}
