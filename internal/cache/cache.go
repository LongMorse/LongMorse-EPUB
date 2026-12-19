// Package cache implements symlink-safe os.OpenRoot atomic disk caches
// for feed pages, persistent generic item-URL indexes, and EPUB archives.
package cache

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
)

const (
	// BrowseBudgetBytes bounds cached browse feed page storage separately from EPUBs.
	BrowseBudgetBytes int64 = 8 * 1024 * 1024
	// ItemIndexBudgetBytes bounds the persistent generic feed item-URL index.
	ItemIndexBudgetBytes int64 = 16 * 1024 * 1024
	// MaxItemEntriesPerFeed caps stored items per generic feed index file.
	MaxItemEntriesPerFeed = 8000

	maxFeedDecompressedBytes int64 = 4 * 1024 * 1024
	maxEPUBSizeBytes         int64 = 50 * 1024 * 1024
	touchThrottleInterval          = time.Hour
)

var (
	errCacheClosed = errors.New("cache is closed")
	segmentRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	zipMagic       = []byte{'P', 'K', 0x03, 0x04}
)

// Options configures disk cache bounds and TTLs.
type Options struct {
	RootDir     string
	MaxBytes    int64
	InactiveTTL time.Duration
	Now         func() time.Time
}

// FeedMeta stores HTTP validators and freshness timestamps for a cached feed page.
type FeedMeta struct {
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	FetchedAt    time.Time `json:"fetchedAt"`
	LastAccessAt time.Time `json:"lastAccessAt"`
	SizeBytes    int64     `json:"sizeBytes"`
}

// ItemIndexEntry stores a persistent URL resolution mapping for a generic feed item.
type ItemIndexEntry struct {
	URL          string    `json:"url"`
	Title        string    `json:"title"`
	LastAccessAt time.Time `json:"lastAccessAt"`
}

type itemIndexFile struct {
	Entries map[string]ItemIndexEntry `json:"entries"`
}

// EPUBMeta stores integrity and LRU metadata for a cached EPUB archive.
type EPUBMeta struct {
	WorkRef      string    `json:"workRef"`
	SourceHost   string    `json:"sourceHost"`
	SizeBytes    int64     `json:"sizeBytes"`
	FetchedAt    time.Time `json:"fetchedAt"`
	LastAccessAt time.Time `json:"lastAccessAt"`
}

// Cache manages isolated disk caches under an os.Root directory handle
// using independent per-partition mutexes (browseMu, itemsMu, epubMu).
// Normal operations hold at most one partition lock; only Close acquires all
// three in fixed order (browseMu -> itemsMu -> epubMu).
type Cache struct {
	browseMu    sync.Mutex
	itemsMu     sync.Mutex
	epubMu      sync.Mutex
	root        *os.Root
	maxBytes    int64
	inactiveTTL time.Duration
	now         func() time.Time
}

// New initializes cache subdirectories (0755) and returns an os.OpenRoot-backed Cache.
func New(opts Options) (*Cache, error) {
	if strings.TrimSpace(opts.RootDir) == "" {
		return nil, errors.New("cache root directory must not be empty")
	}
	subDirs := []string{
		opts.RootDir,
		filepath.Join(opts.RootDir, "feeds", "browse"),
		filepath.Join(opts.RootDir, "feeds", "items"),
		filepath.Join(opts.RootDir, "epubs", "gutenberg"),
		filepath.Join(opts.RootDir, "epubs", "feeds"),
	}
	for _, d := range subDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create cache dir %q: %w", d, err)
		}
	}
	root, err := os.OpenRoot(opts.RootDir)
	if err != nil {
		return nil, fmt.Errorf("open cache root %q: %w", opts.RootDir, err)
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Cache{
		root:        root,
		maxBytes:    opts.MaxBytes,
		inactiveTTL: opts.InactiveTTL,
		now:         now,
	}, nil
}

// Close releases the underlying os.Root file descriptor.
func (c *Cache) Close() error {
	c.browseMu.Lock()
	defer c.browseMu.Unlock()
	c.itemsMu.Lock()
	defer c.itemsMu.Unlock()
	c.epubMu.Lock()
	defer c.epubMu.Unlock()

	if c.root == nil {
		return nil
	}
	err := c.root.Close()
	c.root = nil
	return err
}

// MaxBytes returns the configured EPUB disk cache cap (0 means unlimited).
func (c *Cache) MaxBytes() int64 {
	return c.maxBytes
}

// GetBrowse returns a cached browse feed page, freshness state, and whether a hit was found.
func (c *Cache) GetBrowse(feedID, pageKey string, freshTTL time.Duration) (feeds.ParsedPage, FeedMeta, bool, bool) {
	if !isSafeSegment(feedID) || !isSafeSegment(pageKey) {
		return feeds.ParsedPage{}, FeedMeta{}, false, false
	}
	c.browseMu.Lock()
	defer c.browseMu.Unlock()
	if c.root == nil {
		return feeds.ParsedPage{}, FeedMeta{}, false, false
	}
	return c.getBrowseLocked(feedID, pageKey, freshTTL, true)
}

func (c *Cache) getBrowseLocked(feedID, pageKey string, freshTTL time.Duration, touch bool) (feeds.ParsedPage, FeedMeta, bool, bool) {
	baseRel := path.Join("feeds", "browse", feedID, pageKey)
	metaRel := baseRel + ".meta.json"
	dataRel := baseRel + ".dat.gz"

	meta, err := c.readFeedMetaLocked(metaRel)
	if err != nil {
		return feeds.ParsedPage{}, FeedMeta{}, false, false
	}
	page, err := c.readGzipPageLocked(dataRel)
	if err != nil || page.SchemaVersion != 1 {
		c.removeFilesLocked(metaRel, dataRel)
		return feeds.ParsedPage{}, FeedMeta{}, false, false
	}

	now := c.now().UTC()
	isFresh := freshTTL > 0 && now.Sub(meta.FetchedAt) < freshTTL
	if touch && now.Sub(meta.LastAccessAt) >= touchThrottleInterval {
		meta.LastAccessAt = now
		_ = c.writeJSONAtomicLocked(metaRel, meta) //nolint:errcheck // best-effort access timestamp update
	}
	return page, meta, isFresh, true
}

// GetCachedBrowseItemsReadOnly loads already-cached index items for a generic feed without network I/O.
func (c *Cache) GetCachedBrowseItemsReadOnly(feedID string) []feeds.FeedItem {
	if !isSafeSegment(feedID) {
		return nil
	}
	c.browseMu.Lock()
	defer c.browseMu.Unlock()
	if c.root == nil {
		return nil
	}
	page, _, _, ok := c.getBrowseLocked(feedID, "index", time.Hour, false)
	if !ok {
		return nil
	}
	return page.Items
}

// PutBrowse atomically writes a feed browse page and prunes browse storage to BrowseBudgetBytes.
func (c *Cache) PutBrowse(feedID, pageKey string, page feeds.ParsedPage, etag, lastModified string) (FeedMeta, error) {
	if !isSafeSegment(feedID) || !isSafeSegment(pageKey) {
		return FeedMeta{}, errors.New("invalid browse cache key")
	}
	page.SchemaVersion = 1
	if page.Items == nil {
		page.Items = make([]feeds.FeedItem, 0)
	}
	gzBytes, err := encodeGzipJSON(page)
	if err != nil {
		return FeedMeta{}, err
	}

	c.browseMu.Lock()
	defer c.browseMu.Unlock()
	if c.root == nil {
		return FeedMeta{}, errCacheClosed
	}

	dirRel := path.Join("feeds", "browse", feedID)
	if err := c.root.MkdirAll(dirRel, 0o755); err != nil {
		return FeedMeta{}, err
	}

	baseRel := path.Join(dirRel, pageKey)
	if err := c.writeBytesAtomicLocked(dirRel, baseRel+".dat.gz", gzBytes); err != nil {
		return FeedMeta{}, err
	}
	now := c.now().UTC()
	meta := FeedMeta{
		ETag:         etag,
		LastModified: lastModified,
		FetchedAt:    now,
		LastAccessAt: now,
		SizeBytes:    int64(len(gzBytes)),
	}
	if err := c.writeJSONAtomicLocked(baseRel+".meta.json", meta); err != nil {
		return FeedMeta{}, err
	}
	c.pruneBrowseLocked(baseRel + ".dat.gz")
	return meta, nil
}

// TouchBrowseConditional updates validators and FetchedAt on HTTP 304 Not Modified.
func (c *Cache) TouchBrowseConditional(feedID, pageKey, etag, lastModified string) (FeedMeta, error) {
	if !isSafeSegment(feedID) || !isSafeSegment(pageKey) {
		return FeedMeta{}, errors.New("invalid browse cache key")
	}
	c.browseMu.Lock()
	defer c.browseMu.Unlock()
	if c.root == nil {
		return FeedMeta{}, errCacheClosed
	}

	metaRel := path.Join("feeds", "browse", feedID, pageKey+".meta.json")
	meta, err := c.readFeedMetaLocked(metaRel)
	if err != nil {
		return FeedMeta{}, err
	}
	now := c.now().UTC()
	meta.FetchedAt = now
	meta.LastAccessAt = now
	if etag != "" {
		meta.ETag = etag
	}
	if lastModified != "" {
		meta.LastModified = lastModified
	}
	if err := c.writeJSONAtomicLocked(metaRel, meta); err != nil {
		return FeedMeta{}, err
	}
	return meta, nil
}

// UpsertFeedItems merges generic feed items into /cache/feeds/items/<feedID>.json
// bounded to MaxItemEntriesPerFeed per feed and ItemIndexBudgetBytes overall.
func (c *Cache) UpsertFeedItems(feedID string, items []feeds.FeedItem) error {
	if !isSafeSegment(feedID) {
		return errors.New("invalid feed ID")
	}
	c.itemsMu.Lock()
	defer c.itemsMu.Unlock()
	if c.root == nil {
		return errCacheClosed
	}

	idxRel := path.Join("feeds", "items", feedID+".json")
	idx, err := c.readItemIndexLocked(idxRel)
	existed := err == nil
	if !existed {
		idx = itemIndexFile{Entries: make(map[string]ItemIndexEntry)}
	}
	now := c.now().UTC()
	if !mergeFeedItemsLocked(&idx, feedID, items, now) && existed {
		return nil
	}
	trimItemMap(&idx, MaxItemEntriesPerFeed)
	if err := c.writeJSONAtomicLocked(idxRel, idx); err != nil {
		return err
	}
	c.pruneItemIndexesLocked()
	return nil
}

func mergeFeedItemsLocked(idx *itemIndexFile, feedID string, items []feeds.FeedItem, now time.Time) bool {
	dirty := false
	prefix := feedID + "/"
	for _, it := range items {
		if it.DirectEPUBURL == "" || !strings.HasPrefix(it.WorkRef, prefix) {
			continue
		}
		itemKey := strings.TrimPrefix(it.WorkRef, prefix)
		if !isSafeSegment(itemKey) {
			continue
		}
		if prev, ok := idx.Entries[itemKey]; ok &&
			prev.URL == it.DirectEPUBURL &&
			prev.Title == it.Title &&
			now.Sub(prev.LastAccessAt) < touchThrottleInterval {
			continue
		}
		idx.Entries[itemKey] = ItemIndexEntry{
			URL:          it.DirectEPUBURL,
			Title:        it.Title,
			LastAccessAt: now,
		}
		dirty = true
	}
	return dirty
}

// ResolveFeedItemURL returns the persisted upstream EPUB URL for <feedID>/<itemKey>.
func (c *Cache) ResolveFeedItemURL(feedID, itemKey string) (string, bool) {
	if !isSafeSegment(feedID) || !isSafeSegment(itemKey) {
		return "", false
	}
	c.itemsMu.Lock()
	defer c.itemsMu.Unlock()
	if c.root == nil {
		return "", false
	}

	idxRel := path.Join("feeds", "items", feedID+".json")
	idx, err := c.readItemIndexLocked(idxRel)
	if err != nil {
		return "", false
	}
	entry, ok := idx.Entries[itemKey]
	if !ok || entry.URL == "" {
		return "", false
	}
	now := c.now().UTC()
	if now.Sub(entry.LastAccessAt) >= touchThrottleInterval {
		entry.LastAccessAt = now
		idx.Entries[itemKey] = entry
		_ = c.writeJSONAtomicLocked(idxRel, idx) //nolint:errcheck // best-effort access timestamp update
	}
	return entry.URL, true
}

// CreateTempEPUBFile creates a unique 0644 temp file inside dirRel under /cache/epubs/.
func (c *Cache) CreateTempEPUBFile(subDir string) (*os.File, string, error) {
	fullDirRel, err := epubSubDirRel(subDir)
	if err != nil {
		return nil, "", err
	}
	c.epubMu.Lock()
	defer c.epubMu.Unlock()
	if c.root == nil {
		return nil, "", errCacheClosed
	}

	if err := c.root.MkdirAll(fullDirRel, 0o755); err != nil {
		return nil, "", err
	}
	name, err := randomTempName("epub")
	if err != nil {
		return nil, "", err
	}
	rel := path.Join(fullDirRel, name)
	f, err := c.root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, "", err
	}
	return f, name, nil
}

// OpenReadOnlyTempEPUB opens a still-uncommitted temp EPUB inside subDir with its own FD.
func (c *Cache) OpenReadOnlyTempEPUB(subDir, tmpName string) (*os.File, error) {
	fullDirRel, err := epubSubDirRel(subDir)
	if err != nil || !isSafeTempName(tmpName) {
		return nil, errors.New("invalid temp EPUB path")
	}
	c.epubMu.Lock()
	defer c.epubMu.Unlock()
	if c.root == nil {
		return nil, errCacheClosed
	}

	return c.root.Open(path.Join(fullDirRel, tmpName))
}

// RemoveTempEPUB deletes a temporary EPUB file inside subDir.
func (c *Cache) RemoveTempEPUB(subDir, tmpName string) error {
	fullDirRel, err := epubSubDirRel(subDir)
	if err != nil || !isSafeTempName(tmpName) {
		return errors.New("invalid temp EPUB path")
	}
	c.epubMu.Lock()
	defer c.epubMu.Unlock()
	if c.root == nil {
		return errCacheClosed
	}

	return c.root.Remove(path.Join(fullDirRel, tmpName))
}

// CommitTempEPUB syncs, sets 0644 on f, closes f, writes meta atomically, and renames into place.
func (c *Cache) CommitTempEPUB(subDir, tmpName, finalKey string, f *os.File, meta EPUBMeta) error {
	fullDirRel, err := epubSubDirRel(subDir)
	if err != nil || !isSafeSegment(finalKey) || !isSafeTempName(tmpName) {
		return errors.New("invalid EPUB commit arguments")
	}
	if err := finalizeTempFile(f); err != nil {
		return err
	}

	c.epubMu.Lock()
	defer c.epubMu.Unlock()
	if c.root == nil {
		return errCacheClosed
	}

	now := c.now().UTC()
	if meta.FetchedAt.IsZero() {
		meta.FetchedAt = now
	}
	meta.LastAccessAt = now

	tmpRel := path.Join(fullDirRel, tmpName)
	finalRel := path.Join(fullDirRel, finalKey+".epub")
	metaRel := path.Join(fullDirRel, finalKey+".meta.json")
	if err := c.root.Rename(tmpRel, finalRel); err != nil {
		_ = c.root.Remove(tmpRel) //nolint:errcheck // best-effort cleanup on failed commit
		return err
	}
	if err := c.writeJSONAtomicLocked(metaRel, meta); err != nil {
		c.removeFilesLocked(finalRel, metaRel)
		return err
	}
	c.pruneEPUBsLocked(finalRel)
	return nil
}

// OpenEPUB returns a verified read-only *os.File FD (at offset 0) and metadata if cached cleanly.
// Corrupt or non-ZIP files are unlinked immediately (self-healing).
func (c *Cache) OpenEPUB(subDir, finalKey string) (*os.File, EPUBMeta, bool) {
	fullDirRel, err := epubSubDirRel(subDir)
	if err != nil || !isSafeSegment(finalKey) {
		return nil, EPUBMeta{}, false
	}
	c.epubMu.Lock()
	defer c.epubMu.Unlock()
	if c.root == nil {
		return nil, EPUBMeta{}, false
	}

	finalRel := path.Join(fullDirRel, finalKey+".epub")
	metaRel := path.Join(fullDirRel, finalKey+".meta.json")

	meta, err := c.readEPUBMetaLocked(metaRel)
	if err != nil {
		c.removeFilesLocked(finalRel, metaRel)
		return nil, EPUBMeta{}, false
	}
	f, err := c.root.Open(finalRel)
	if err != nil {
		c.removeFilesLocked(metaRel)
		return nil, EPUBMeta{}, false
	}
	if !verifyOpenedEPUBFile(f) {
		_ = f.Close() //nolint:errcheck // closing corrupt entry prior to unlink
		c.removeFilesLocked(finalRel, metaRel)
		return nil, EPUBMeta{}, false
	}

	now := c.now().UTC()
	if now.Sub(meta.LastAccessAt) >= touchThrottleInterval {
		meta.LastAccessAt = now
		_ = c.writeJSONAtomicLocked(metaRel, meta) //nolint:errcheck // best-effort LRU timestamp update
	}
	return f, meta, true
}

// SweepOrphanTempFiles removes stale *.tmp files older than maxAge across all cache partitions sequentially.
func (c *Cache) SweepOrphanTempFiles(maxAge time.Duration) error {
	if err := c.sweepPartitionTempFiles(&c.browseMu, "feeds/browse", maxAge); err != nil {
		return err
	}
	if err := c.sweepPartitionTempFiles(&c.itemsMu, "feeds/items", maxAge); err != nil {
		return err
	}
	return c.sweepPartitionTempFiles(&c.epubMu, "epubs", maxAge)
}

func (c *Cache) sweepPartitionTempFiles(mu *sync.Mutex, treeRel string, maxAge time.Duration) error {
	mu.Lock()
	defer mu.Unlock()
	if c.root == nil {
		return nil
	}

	now := c.now().UTC()
	return fs.WalkDir(c.root.FS(), treeRel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if now.Sub(info.ModTime().UTC()) > maxAge {
			_ = c.root.Remove(p) //nolint:errcheck // best-effort orphan temp sweep
		}
		return nil
	})
}

// Prune enforces configured partition budgets sequentially across browse, items, and epubs.
func (c *Cache) Prune() error {
	c.browseMu.Lock()
	if c.root != nil {
		c.pruneBrowseLocked("")
	}
	c.browseMu.Unlock()

	c.itemsMu.Lock()
	if c.root != nil {
		c.pruneItemIndexesLocked()
	}
	c.itemsMu.Unlock()

	c.epubMu.Lock()
	if c.root != nil {
		c.pruneEPUBsLocked("")
	}
	c.epubMu.Unlock()
	return nil
}

type pruneCandidate struct {
	dataRel      string
	metaRel      string
	size         int64
	lastAccessAt time.Time
}

func (c *Cache) pruneBrowseLocked(protectDataRel string) {
	c.prunePairTreeLocked("feeds/browse", ".dat.gz", BrowseBudgetBytes, 0, protectDataRel)
}

func (c *Cache) pruneEPUBsLocked(protectDataRel string) {
	c.prunePairTreeLocked("epubs", ".epub", c.maxBytes, c.inactiveTTL, protectDataRel)
}

func (c *Cache) prunePairTreeLocked(treeRel, dataExt string, maxBytes int64, inactiveTTL time.Duration, protectDataRel string) {
	if maxBytes <= 0 && inactiveTTL <= 0 {
		return
	}
	now := c.now().UTC()
	candidates, totalBytes := c.collectPairCandidatesLocked(treeRel, dataExt, now, inactiveTTL, protectDataRel)
	if maxBytes <= 0 || totalBytes <= maxBytes {
		return
	}
	slices.SortFunc(candidates, func(a, b pruneCandidate) int {
		if a.lastAccessAt.Before(b.lastAccessAt) {
			return -1
		}
		if a.lastAccessAt.After(b.lastAccessAt) {
			return 1
		}
		return strings.Compare(a.dataRel, b.dataRel)
	})
	for _, item := range candidates {
		if totalBytes <= maxBytes {
			break
		}
		c.removeFilesLocked(item.dataRel, item.metaRel)
		totalBytes -= item.size
	}
}

func (c *Cache) collectPairCandidatesLocked(treeRel, dataExt string, now time.Time, inactiveTTL time.Duration, protectDataRel string) ([]pruneCandidate, int64) {
	var candidates []pruneCandidate
	var totalBytes int64
	err := fs.WalkDir(c.root.FS(), treeRel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), dataExt) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		metaRel := strings.TrimSuffix(p, dataExt) + ".meta.json"
		lastAccess := info.ModTime().UTC()
		if last, ok := c.readLastAccessLocked(metaRel); ok {
			lastAccess = last
		}
		if p != protectDataRel && inactiveTTL > 0 && now.Sub(lastAccess) > inactiveTTL {
			c.removeFilesLocked(p, metaRel)
			return nil
		}
		totalBytes += info.Size()
		if p == protectDataRel {
			return nil
		}
		candidates = append(candidates, pruneCandidate{
			dataRel:      p,
			metaRel:      metaRel,
			size:         info.Size(),
			lastAccessAt: lastAccess,
		})
		return nil
	})
	if err != nil {
		return nil, 0
	}
	return candidates, totalBytes
}

type itemIdxCandidate struct {
	rel  string
	size int64
	data itemIndexFile
}

func (c *Cache) pruneItemIndexesLocked() {
	files, totalBytes := c.collectItemIndexesLocked()
	if totalBytes <= ItemIndexBudgetBytes {
		return
	}
	for i := range files {
		if totalBytes <= ItemIndexBudgetBytes {
			break
		}
		keep := len(files[i].data.Entries) / 2
		trimItemMap(&files[i].data, keep)
		if err := c.writeJSONAtomicLocked(files[i].rel, files[i].data); err == nil {
			if info, sErr := c.root.Stat(files[i].rel); sErr == nil {
				totalBytes = totalBytes - files[i].size + info.Size()
			}
		}
	}
}

func (c *Cache) collectItemIndexesLocked() ([]itemIdxCandidate, int64) {
	dir, err := c.root.Open(path.Join("feeds", "items"))
	if err != nil {
		return nil, 0
	}
	defer dir.Close() //nolint:errcheck // best-effort dir close

	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, 0
	}
	var files []itemIdxCandidate
	var totalBytes int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		rel := path.Join("feeds", "items", e.Name())
		totalBytes += info.Size()
		idx, err := c.readItemIndexLocked(rel)
		if err != nil {
			continue
		}
		files = append(files, itemIdxCandidate{rel: rel, size: info.Size(), data: idx})
	}
	return files, totalBytes
}

func (c *Cache) readLastAccessLocked(metaRel string) (time.Time, bool) {
	raw, err := c.root.ReadFile(metaRel)
	if err != nil {
		return time.Time{}, false
	}
	var m struct {
		LastAccessAt time.Time `json:"lastAccessAt"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.LastAccessAt.IsZero() {
		return time.Time{}, false
	}
	return m.LastAccessAt.UTC(), true
}

func (c *Cache) readFeedMetaLocked(metaRel string) (FeedMeta, error) {
	raw, err := c.root.ReadFile(metaRel)
	if err != nil {
		return FeedMeta{}, err
	}
	var meta FeedMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return FeedMeta{}, err
	}
	return meta, nil
}

func (c *Cache) readEPUBMetaLocked(metaRel string) (EPUBMeta, error) {
	raw, err := c.root.ReadFile(metaRel)
	if err != nil {
		return EPUBMeta{}, err
	}
	var meta EPUBMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return EPUBMeta{}, err
	}
	return meta, nil
}

func (c *Cache) readItemIndexLocked(rel string) (itemIndexFile, error) {
	raw, err := c.root.ReadFile(rel)
	if err != nil {
		return itemIndexFile{}, err
	}
	var idx itemIndexFile
	if err := json.Unmarshal(raw, &idx); err != nil || idx.Entries == nil {
		return itemIndexFile{}, errors.New("corrupt item index")
	}
	return idx, nil
}

func (c *Cache) readGzipPageLocked(dataRel string) (feeds.ParsedPage, error) {
	f, err := c.root.Open(dataRel)
	if err != nil {
		return feeds.ParsedPage{}, err
	}
	defer f.Close() //nolint:errcheck // best-effort read close

	zr, err := gzip.NewReader(f)
	if err != nil {
		return feeds.ParsedPage{}, err
	}
	defer zr.Close() //nolint:errcheck // best-effort gzip reader close

	raw, err := io.ReadAll(io.LimitReader(zr, maxFeedDecompressedBytes+1))
	if err != nil || int64(len(raw)) > maxFeedDecompressedBytes {
		return feeds.ParsedPage{}, errors.New("feed cache gzip payload invalid or oversized")
	}
	var page feeds.ParsedPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return feeds.ParsedPage{}, err
	}
	return page, nil
}

func (c *Cache) writeJSONAtomicLocked(finalRel string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeBytesAtomicLocked(path.Dir(finalRel), finalRel, raw)
}

func (c *Cache) writeBytesAtomicLocked(dirRel, finalRel string, data []byte) error {
	tmpName, err := randomTempName("cache")
	if err != nil {
		return err
	}
	tmpRel := path.Join(dirRel, tmpName)
	f, err := c.root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()             //nolint:errcheck // closing failed temp write
		_ = c.root.Remove(tmpRel) //nolint:errcheck // removing failed temp write
		return err
	}
	if err := finalizeTempFile(f); err != nil {
		_ = c.root.Remove(tmpRel) //nolint:errcheck // removing failed temp finalize
		return err
	}
	if err := c.root.Rename(tmpRel, finalRel); err != nil {
		_ = c.root.Remove(tmpRel) //nolint:errcheck // removing failed rename temp
		return err
	}
	return nil
}

func (c *Cache) removeFilesLocked(rels ...string) {
	for _, r := range rels {
		_ = c.root.Remove(r) //nolint:errcheck // best-effort cleanup
	}
}

func finalizeTempFile(f *os.File) error {
	if err := f.Sync(); err != nil {
		_ = f.Close() //nolint:errcheck // closing failed sync
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close() //nolint:errcheck // closing failed chmod
		return err
	}
	return f.Close()
}

func verifyOpenedEPUBFile(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() < 4 || info.Size() > maxEPUBSizeBytes {
		return false
	}
	var magic [4]byte
	if _, err := f.ReadAt(magic[:], 0); err != nil || !bytes.Equal(magic[:], zipMagic) {
		return false
	}
	_, err = f.Seek(0, io.SeekStart)
	return err == nil
}

func trimItemMap(idx *itemIndexFile, maxEntries int) {
	if len(idx.Entries) <= maxEntries {
		return
	}
	type pair struct {
		key  string
		last time.Time
	}
	list := make([]pair, 0, len(idx.Entries))
	for k, v := range idx.Entries {
		list = append(list, pair{key: k, last: v.LastAccessAt})
	}
	slices.SortFunc(list, func(a, b pair) int {
		if a.last.Before(b.last) {
			return -1
		}
		if a.last.After(b.last) {
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	excess := len(list) - maxEntries
	for i := range excess {
		delete(idx.Entries, list[i].key)
	}
}

func encodeGzipJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func epubSubDirRel(subDir string) (string, error) {
	parts := strings.Split(subDir, "/")
	if len(parts) == 0 || len(parts) > 2 {
		return "", errors.New("invalid epub subdir")
	}
	for _, p := range parts {
		if !isSafeSegment(p) {
			return "", fmt.Errorf("unsafe epub subdir segment %q", p)
		}
	}
	return path.Join("epubs", subDir), nil
}

func isSafeSegment(s string) bool {
	return s != "" && len(s) <= 128 && segmentRe.MatchString(s)
}

func isSafeTempName(s string) bool {
	return strings.HasSuffix(s, ".tmp") && !strings.Contains(s, "/") && !strings.Contains(s, "..")
}

func randomTempName(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b[:]) + ".tmp", nil
}
