package cache

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
)

const (
	maxSearchEntries   = 64
	maxSearchBytes     = 4 * 1024 * 1024
	maxNegativeEntries = 256
	negativeCacheTTL   = 5 * time.Minute
)

// SearchEntry holds a cached live search page and HTTP validators.
type SearchEntry struct {
	Key       string
	Page      feeds.ParsedPage
	FetchedAt time.Time
	SizeBytes int
}

// SearchCache is a bounded in-memory LRU cache for live search pages.
type SearchCache struct {
	lru *lruCache[string, SearchEntry]
	now func() time.Time
}

// NewSearchCache constructs an in-memory search LRU cache (64 entries / 4 MiB max).
func NewSearchCache(now func() time.Time) *SearchCache {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &SearchCache{
		lru: newLRUCache[string, SearchEntry](maxSearchEntries, maxSearchBytes, func(e SearchEntry) int {
			return e.SizeBytes
		}),
		now: now,
	}
}

// ScopedSearchCacheKey constructs a collision-free key from normalized scope, query,
// sorted field_* parameters, and pagination cursor.
func ScopedSearchCacheKey(scopeID, query string, fields map[string]string, cursor string) string {
	scope := strings.TrimSpace(scopeID)
	if scope == "gutenberg" || strings.HasPrefix(scope, "gutenberg-") {
		scope = "gutenberg"
	}
	normQ := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(query))), " ")

	var fieldParts []string
	if len(fields) > 0 {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			v := strings.TrimSpace(fields[k])
			if v != "" {
				fieldParts = append(fieldParts, k+"="+v)
			}
		}
	}
	return scope + "\x00" + normQ + "\x00" + strings.Join(fieldParts, "\x01") + "\x00" + cursor
}

// Get returns a cached SearchEntry and whether FetchedAt is still within freshTTL.
func (s *SearchCache) Get(key string, freshTTL time.Duration) (SearchEntry, bool, bool) {
	return s.GetPage(key, freshTTL)
}

// GetPage returns a cached SearchEntry and whether FetchedAt is still within freshTTL.
func (s *SearchCache) GetPage(key string, freshTTL time.Duration) (SearchEntry, bool, bool) {
	entry, ok := s.lru.get(key, true)
	if !ok {
		return SearchEntry{}, false, false
	}
	isFresh := freshTTL > 0 && s.now().UTC().Sub(entry.FetchedAt) < freshTTL
	return entry, isFresh, true
}

// Put stores a SearchEntry and enforces entry-count and byte-size LRU caps.
func (s *SearchCache) Put(key string, page feeds.ParsedPage) SearchEntry {
	return s.PutPage(key, page)
}

// PutPage stores a SearchEntry and enforces entry-count and byte-size LRU caps.
func (s *SearchCache) PutPage(key string, page feeds.ParsedPage) SearchEntry {
	page.SchemaVersion = 1
	if page.Items == nil {
		page.Items = make([]feeds.FeedItem, 0)
	}
	raw, err := json.Marshal(page)
	sizeBytes := len(raw)
	if err != nil {
		sizeBytes = 1024
	}
	entry := SearchEntry{
		Key:       key,
		Page:      page,
		FetchedAt: s.now().UTC(),
		SizeBytes: sizeBytes,
	}
	s.lru.put(key, entry, nil)
	return entry
}

// NegativeEntry records a deterministic non-transient EPUB failure.
type NegativeEntry struct {
	Key        string
	StatusCode int
	Code       string
	Message    string
	RecordedAt time.Time
}

// NegativeCache stores deterministic 404 / oversized / non-ZIP EPUB failures up to 5m.
type NegativeCache struct {
	lru *lruCache[string, NegativeEntry]
	now func() time.Time
}

// NewNegativeCache allocates a bounded deterministic failure cache.
func NewNegativeCache(now func() time.Time) *NegativeCache {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &NegativeCache{
		lru: newLRUCache[string, NegativeEntry](maxNegativeEntries, 0, nil),
		now: now,
	}
}

// Get returns a non-expired negative entry, evicting expired hits lazily.
func (n *NegativeCache) Get(key string) (NegativeEntry, bool) {
	now := n.now().UTC()
	return n.lru.getOrDelete(key, func(e NegativeEntry) bool {
		return now.Sub(e.RecordedAt) < negativeCacheTTL
	})
}

// Put records a deterministic failure entry.
func (n *NegativeCache) Put(key string, statusCode int, code, message string) {
	n.lru.put(key, NegativeEntry{
		Key:        key,
		StatusCode: statusCode,
		Code:       code,
		Message:    message,
		RecordedAt: n.now().UTC(),
	}, nil)
}

// PassthroughTracker coordinates cleanup of >MaxBytes uncached EPUB temp files across
// singleflight waiters and early client disconnects.
type PassthroughTracker struct {
	mu     sync.Mutex
	active map[string]*passthroughEntry
}

type passthroughFile struct {
	subDir  string
	tmpName string
}

type passthroughEntry struct {
	refs  int
	temps []passthroughFile
}

// NewPassthroughTracker allocates a refcounted temp-file cleanup tracker.
func NewPassthroughTracker() *PassthroughTracker {
	return &PassthroughTracker{
		active: make(map[string]*passthroughEntry),
	}
}

// AcquireLease increments the reference count for workRef before waiting on singleflight.
func (p *PassthroughTracker) AcquireLease(workRef string) func(diskCache *Cache) {
	p.mu.Lock()
	entry, ok := p.active[workRef]
	if !ok {
		entry = &passthroughEntry{}
		p.active[workRef] = entry
	}
	entry.refs++
	p.mu.Unlock()

	var once sync.Once
	return func(diskCache *Cache) {
		once.Do(func() {
			p.releaseLease(workRef, entry, diskCache)
		})
	}
}

// RegisterTemp associates a closed temporary passthrough file with active leases on workRef.
// If no leases remain, it removes the file immediately.
func (p *PassthroughTracker) RegisterTemp(workRef, subDir, tmpName string, f *os.File, diskCache *Cache) {
	if f != nil {
		_ = f.Close() //nolint:errcheck // closing passthrough writer before read-only opens
	}
	p.mu.Lock()
	entry, ok := p.active[workRef]
	if !ok || entry.refs <= 0 {
		p.mu.Unlock()
		if diskCache != nil {
			_ = diskCache.RemoveTempEPUB(subDir, tmpName) //nolint:errcheck // immediate orphan cleanup
		}
		return
	}
	entry.temps = append(entry.temps, passthroughFile{subDir: subDir, tmpName: tmpName})
	p.mu.Unlock()
}

func (p *PassthroughTracker) releaseLease(workRef string, entry *passthroughEntry, diskCache *Cache) {
	p.mu.Lock()
	entry.refs--
	var toRemove []passthroughFile
	if entry.refs <= 0 {
		delete(p.active, workRef)
		toRemove = entry.temps
		entry.temps = nil
	}
	p.mu.Unlock()

	if diskCache != nil {
		for _, tf := range toRemove {
			_ = diskCache.RemoveTempEPUB(tf.subDir, tf.tmpName) //nolint:errcheck // immediate passthrough cleanup
		}
	}
}
