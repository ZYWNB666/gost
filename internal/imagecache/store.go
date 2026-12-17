package imagecache

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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
var errMetadataSizeLimit = errors.New("cache metadata too large")
var errPolicyChanged = errors.New("cache policy changed before publication")

// Retain the previous 32 KiB representation budget plus room for timings.
const maxMetadataSize = 33 << 10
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

// Cache hits only need the representation. Skip diagnostic fields when reading.
type cachedRepresentation struct {
	Size     int64       `json:"size"`
	Modified int64       `json:"modified"`
	Header   http.Header `json:"header"`
}

type fileMetadata struct {
	cachedRepresentation
	DownloadDurationMS float64          `json:"download_duration_ms"`
	Timings            *downloadTimings `json:"timings,omitempty"`
}

type diskStore struct {
	dir string
	// mu serializes filesystem publication and lookup. indexMu is held only
	// for in-memory changes, so unknown IDs never wait for background disk I/O.
	mu         sync.Mutex
	indexMu    sync.RWMutex
	index      map[string]fileEntry
	spares     map[string][]fileEntry // Duplicates found during migration, excluding the indexed copy.
	hours      map[string]struct{}
	ttl        time.Duration
	pinnedDirs map[string]struct{} // Full directory paths, protected by mu.
}

func openStore(dir string, ttl time.Duration, pinnedHours ...string) (*diskStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &diskStore{dir: dir, index: make(map[string]fileEntry), hours: make(map[string]struct{}), spares: make(map[string][]fileEntry)}
	s.setRetention(ttl, pinnedHours)
	if err := s.scanDirectory(dir, true); err != nil {
		return nil, err
	}
	s.pruneHoursLocked()
	return s, nil
}

// Hold the same lock as lookups, publication and cleanup. In-flight requests
// must never combine an earlier TTL with a newly unpinned directory.
func (s *diskStore) setRetention(ttl time.Duration, hours []string) {
	dirs := make(map[string]struct{}, len(hours))
	for _, hour := range hours {
		dirs[filepath.Join(s.dir, hour)] = struct{}{}
	}
	s.mu.Lock()
	s.ttl, s.pinnedDirs = ttl, dirs
	s.indexMu.Lock()
	for id := range s.spares {
		s.selectCopyLocked(id)
	}
	s.indexMu.Unlock()
	s.mu.Unlock()
}

func (s *diskStore) isPinned(dir string) bool {
	_, pinned := s.pinnedDirs[dir]
	return pinned
}

func (s *diskStore) expired(e fileEntry, now time.Time) bool {
	return !now.Before(e.modified.Add(s.ttl)) && !s.isPinned(filepath.Dir(e.path))
}

// Prefer a pinned copy, then the latest modification time. Only IDs with
// multiple files on disk need attention when the pin list changes.
func (s *diskStore) selectCopyLocked(id string) {
	best, ok := s.index[id]
	others := s.spares[id]
	if !ok {
		if len(others) == 0 {
			return
		}
		best, others = others[0], others[1:]
	}
	for i, candidate := range others {
		pinned := s.isPinned(filepath.Dir(candidate.path))
		current := s.isPinned(filepath.Dir(best.path))
		if (pinned && !current) || (pinned == current && candidate.modified.After(best.modified)) {
			best, others[i] = candidate, best
		}
	}
	s.index[id] = best
	if len(others) == 0 {
		delete(s.spares, id)
	} else {
		s.spares[id] = others
	}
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
				entry := fileEntry{path: path, size: info.Size(), modified: info.ModTime()}
				if previous, ok := s.index[e.Name()]; ok {
					if s.isPinned(dir) || s.isPinned(filepath.Dir(previous.path)) {
						s.spares[e.Name()] = append(s.spares[e.Name()], entry)
						s.selectCopyLocked(e.Name())
						continue
					}
					if !entry.modified.After(previous.modified) {
						removeFile(path)
						continue
					}
					removeFile(previous.path)
				}
				s.index[e.Name()] = entry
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
		if exists && filepath.Dir(entry.path) != dir {
			// The indexed copy may be in another hour. Keep the metadata of
			// an unindexed duplicate that was retained alongside a pinned ID.
			_, statErr := os.Lstat(filepath.Join(dir, id))
			exists = !os.IsNotExist(statErr)
		}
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
	if len(s.spares[id]) > 0 {
		s.selectCopyLocked(id)
	}
	s.indexMu.Unlock()
	removeFile(entry.path)
}

func (s *diskStore) pruneHoursLocked() {
	for dir := range s.hours {
		if s.isPinned(dir) {
			continue
		}
		// Remove only empty directories, never an hour based on its name:
		// files can have different write times and TTL is hot-reloadable.
		_ = os.Remove(filepath.Join(dir, ".metadata"))
		if err := os.Remove(dir); err == nil || os.IsNotExist(err) {
			delete(s.hours, dir)
		}
	}
}

func (s *diskStore) expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entries := range s.spares {
		entries = slices.DeleteFunc(entries, func(e fileEntry) bool {
			if !s.expired(e, now) {
				return false
			}
			removeFile(e.path)
			return true
		})
		if len(entries) == 0 {
			delete(s.spares, id)
		} else {
			s.spares[id] = entries
		}
	}
	for id, e := range s.index {
		if s.expired(e, now) {
			s.removeLocked(id)
		}
	}
	s.pruneHoursLocked()
}

func (s *diskStore) lookup(id string, maxSize int64) (*http.Response, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupLocked(id, maxSize)
}

func (s *diskStore) lookupLocked(id string, maxSize int64) (*http.Response, bool) {
	r, reason := s.lookupLockedReason(id, maxSize)
	return r, reason == ""
}

func (s *diskStore) lookupReason(id string, maxSize int64) (*http.Response, string) {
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
	return s.lookupLockedReason(id, maxSize)
}

func (s *diskStore) lookupLockedReason(id string, maxSize int64) (*http.Response, string) {
	reason := "not_found"
	for {
		e, ok := s.index[id]
		if !ok {
			return nil, reason
		}
		resp, failure := s.openEntry(e, maxSize)
		if failure == "" || failure == "size_limit" {
			return resp, failure
		}
		reason = failure
		s.removeLocked(id)
	}
}

func (s *diskStore) openEntry(e fileEntry, maxSize int64) (*http.Response, string) {
	if s.expired(e, time.Now()) {
		return nil, "expired"
	}
	if e.size > maxSize {
		return nil, "size_limit"
	}
	path := e.path
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != e.size || !info.ModTime().Equal(e.modified) {
		return nil, "file_changed_or_unavailable"
	}
	metaFile, err := os.Open(metadataPath(path))
	if err != nil {
		return nil, "metadata_unavailable"
	}
	var meta cachedRepresentation
	err = json.NewDecoder(io.LimitReader(metaFile, maxMetadataSize)).Decode(&meta)
	metaFile.Close()
	if err != nil || meta.Size != e.size || meta.Modified != e.modified.UnixNano() {
		return nil, "metadata_invalid"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "file_unavailable"
	}
	return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1, Header: meta.Header.Clone(), Body: f, ContentLength: e.size}, ""
}

// capture is best effort: a disk error or size limit never stops forwarding.
// Only a complete response is committed under its public ID filename.
type capture struct {
	store            *diskStore
	file             *os.File
	size             int64
	max              int64
	failed           error
	published        bool
	publishAllowed   func() bool
	downloadDuration time.Duration
	timings          *downloadTimings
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

func (c *capture) commit(id string, header http.Header) error {
	return c.commitWithClock(id, header, time.Now)
}

func (c *capture) commitWithClock(id string, header http.Header, clock func() time.Time) error {
	defer c.discard()
	if c.failed != nil {
		return c.failed
	}
	// Another request may already have published this immutable ID. Keep its
	// complete file and discard our private staging file without more fsyncs.
	// Lowering maxFileSize limits serving, not ownership of a retained ID.
	if cached, ok := c.store.lookup(id, math.MaxInt64); ok {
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
	meta := fileMetadata{
		cachedRepresentation: cachedRepresentation{Size: info.Size(), Modified: info.ModTime().UnixNano(), Header: header.Clone()},
		DownloadDurationMS:   milliseconds(c.downloadDuration),
		Timings:              c.timings,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if len(data) > maxMetadataSize {
		return errMetadataSizeLimit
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
	if cached, ok := c.store.lookupLocked(id, math.MaxInt64); ok {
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
