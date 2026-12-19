package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
)

func TestCacheBrowseItemsEPUBIsolationAndSelfHealing(t *testing.T) {
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	rootDir := t.TempDir()
	c, err := New(Options{
		RootDir:     rootDir,
		MaxBytes:    20 * 1024 * 1024,
		InactiveTTL: 24 * time.Hour,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close cache: %v", err)
		}
	})

	// 1. Browse cache write/read/304 touch + permission check (0755/0644).
	page1 := feeds.ParsedPage{
		SchemaVersion: 1,
		Items: []feeds.FeedItem{
			{WorkRef: "gutenberg/1342", Title: "Pride and Prejudice", Subtitle: "Jane Austen"},
		},
		NextCursor: "p26",
	}
	if _, err := c.PutBrowse("gutenberg-popular", "p1", page1, `"e1"`, "Mon, 01 Dec 2026 00:00:00 GMT"); err != nil {
		t.Fatalf("PutBrowse: %v", err)
	}
	gotPage, meta, fresh, hit := c.GetBrowse("gutenberg-popular", "p1", time.Hour)
	if !hit || !fresh || gotPage.NextCursor != "p26" || meta.ETag != `"e1"` {
		t.Fatalf("GetBrowse = (%+v, %+v, fresh=%v, hit=%v)", gotPage, meta, fresh, hit)
	}
	info, err := os.Stat(filepath.Join(rootDir, "feeds", "browse", "gutenberg-popular", "p1.dat.gz"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("unexpected browse file mode: err=%v mode=%v", err, info)
	}

	now = now.Add(2 * time.Hour)
	if _, _, freshAfter, hitAfter := c.GetBrowse("gutenberg-popular", "p1", time.Hour); !hitAfter || freshAfter {
		t.Fatalf("expected stale hit after TTL, got hit=%v fresh=%v", hitAfter, freshAfter)
	}
	if touched, err := c.TouchBrowseConditional("gutenberg-popular", "p1", `"e2"`, ""); err != nil || touched.ETag != `"e2"` {
		t.Fatalf("TouchBrowseConditional: (%+v, %v)", touched, err)
	}

	// 2. Persistent generic item index isolated in single per-feed JSON file.
	itemKey := strings.Repeat("a", 24)
	if err := c.UpsertFeedItems("custom-feed", []feeds.FeedItem{
		{WorkRef: "custom-feed/" + itemKey, Title: "Book", DirectEPUBURL: "https://books.example.org/1.epub"},
	}); err != nil {
		t.Fatalf("UpsertFeedItems: %v", err)
	}
	if u, ok := c.ResolveFeedItemURL("custom-feed", itemKey); !ok || u != "https://books.example.org/1.epub" {
		t.Fatalf("ResolveFeedItemURL = (%q, %v)", u, ok)
	}

	// 3. EPUB atomic commit, FD open/stream, corrupt self-healing, and symlink escape rejection.
	tf, tmpName, err := c.CreateTempEPUBFile("gutenberg")
	if err != nil {
		t.Fatalf("CreateTempEPUBFile: %v", err)
	}
	if _, err := tf.Write([]byte("PK\x03\x04valid-epub-archive")); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	if err := c.CommitTempEPUB("gutenberg", tmpName, "1342", tf, EPUBMeta{
		WorkRef:    "gutenberg/1342",
		SourceHost: "www.gutenberg.org",
		SizeBytes:  int64(len("PK\x03\x04valid-epub-archive")),
	}); err != nil {
		t.Fatalf("CommitTempEPUB: %v", err)
	}
	ef, em, ok := c.OpenEPUB("gutenberg", "1342")
	if !ok || em.SourceHost != "www.gutenberg.org" {
		t.Fatalf("OpenEPUB failed: (%+v, %v)", em, ok)
	}
	data, err := io.ReadAll(ef)
	if err != nil || string(data) != "PK\x03\x04valid-epub-archive" {
		t.Fatalf("read opened EPUB: %q err=%v", data, err)
	}
	if err := ef.Close(); err != nil {
		t.Fatalf("close opened EPUB: %v", err)
	}

	// Corrupt EPUB self-heals on read (returns false and deletes broken file).
	epubPath := filepath.Join(rootDir, "epubs", "gutenberg", "1342.epub")
	if err := os.WriteFile(epubPath, []byte("HTML not zip"), 0o644); err != nil {
		t.Fatalf("corrupt epub: %v", err)
	}
	if _, _, ok := c.OpenEPUB("gutenberg", "1342"); ok {
		t.Fatalf("expected corrupt EPUB to fail open")
	}
	if _, err := os.Stat(epubPath); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt EPUB unlinked, got err=%v", err)
	}

	// Symlink escape inside root fails OpenEPUB.
	outsideFile := filepath.Join(t.TempDir(), "secret.epub")
	if err := os.WriteFile(outsideFile, []byte("PK\x03\x04secret"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "epubs", "gutenberg", "9999.epub")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, _, ok := c.OpenEPUB("gutenberg", "9999"); ok {
		t.Fatalf("expected symlink escape to be rejected")
	}
}

func TestEPUBPruneSweepSearchLRUAndPassthrough(t *testing.T) {
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	rootDir := t.TempDir()
	c, err := New(Options{
		RootDir:     rootDir,
		MaxBytes:    25,
		InactiveTTL: 2 * time.Hour,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("New cache: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close cache: %v", err)
		}
	})

	// Commit two 16-byte EPUBs sequentially -> MaxBytes=25 evicts oldest (1).
	for i := range 2 {
		tf, tmp, err := c.CreateTempEPUBFile("gutenberg")
		if err != nil {
			t.Fatalf("CreateTempEPUBFile: %v", err)
		}
		if _, err := tf.Write([]byte("PK\x03\x04123456789012")); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := c.CommitTempEPUB("gutenberg", tmp, fmt.Sprintf("%d", i+1), tf, EPUBMeta{
			WorkRef:   fmt.Sprintf("gutenberg/%d", i+1),
			SizeBytes: 16,
		}); err != nil {
			t.Fatalf("commit %d: %v", i+1, err)
		}
		now = now.Add(time.Minute)
	}
	if _, _, ok := c.OpenEPUB("gutenberg", "1"); ok {
		t.Fatalf("expected EPUB 1 evicted by LRU")
	}
	if f2, _, ok := c.OpenEPUB("gutenberg", "2"); !ok {
		t.Fatalf("expected EPUB 2 retained")
	} else if err := f2.Close(); err != nil {
		t.Fatalf("close f2: %v", err)
	}

	// Orphan temp sweep.
	orphanFile, orphanName, err := c.CreateTempEPUBFile("gutenberg")
	if err != nil {
		t.Fatalf("orphan temp: %v", err)
	}
	if err := orphanFile.Close(); err != nil {
		t.Fatalf("close orphan temp: %v", err)
	}
	oldMod := now.Add(-10 * time.Minute)
	orphanPath := filepath.Join(rootDir, "epubs", "gutenberg", orphanName)
	if err := os.Chtimes(orphanPath, oldMod, oldMod); err != nil {
		t.Fatalf("chtimes orphan temp: %v", err)
	}
	if err := c.SweepOrphanTempFiles(5 * time.Minute); err != nil {
		t.Fatalf("SweepOrphanTempFiles: %v", err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected orphan temp deleted, err=%v", err)
	}

	// Search LRU normalized keys + NegativeCache + PassthroughTracker cleanup.
	sc := NewSearchCache(clock)
	sc.PutPage(ScopedSearchCacheKey("gutenberg", "  Pride  AND  Prejudice ", nil, "p2"), feeds.ParsedPage{Items: []feeds.FeedItem{{WorkRef: "gutenberg/1342", Title: "P"}}})
	if _, fresh, ok := sc.GetPage(ScopedSearchCacheKey("gutenberg-popular", "pride and prejudice", nil, "p2"), time.Hour); !ok || !fresh {
		t.Fatalf("expected normalized search hit")
	}

	nc := NewNegativeCache(clock)
	nc.Put("gutenberg/999999", 404, "not_found", "missing")
	if e, ok := nc.Get("gutenberg/999999"); !ok || e.StatusCode != 404 {
		t.Fatalf("expected negative cache hit, got %+v ok=%v", e, ok)
	}
	now = now.Add(6 * time.Minute)
	if _, ok := nc.Get("gutenberg/999999"); ok {
		t.Fatalf("expected negative cache entry expired")
	}

	pt := NewPassthroughTracker()
	rel1 := pt.AcquireLease("gutenberg/88")
	rel2 := pt.AcquireLease("gutenberg/88")
	tf, ptTmp, err := c.CreateTempEPUBFile("gutenberg")
	if err != nil {
		t.Fatalf("passthrough temp: %v", err)
	}
	if _, err := tf.Write([]byte("PK\x03\x04big-passthrough")); err != nil {
		t.Fatalf("write passthrough: %v", err)
	}
	pt.RegisterTemp("gutenberg/88", "gutenberg", ptTmp, tf, c)
	ptPath := filepath.Join(rootDir, "epubs", "gutenberg", ptTmp)
	rel1(c)
	if _, err := os.Stat(ptPath); err != nil {
		t.Fatalf("expected temp kept while lease 2 active, err=%v", err)
	}
	rel2(c)
	if _, err := os.Stat(ptPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp unlinked at refcount 0, err=%v", err)
	}
}

func TestScopedSearchKeyAndUpsertSkipWrite(t *testing.T) {
	k1 := ScopedSearchCacheKey("gutenberg-popular", "  Dorian Gray ", map[string]string{"author": "Wilde", "lang": "en"}, "")
	k2 := ScopedSearchCacheKey("gutenberg-latest", "dorian   gray", map[string]string{"lang": "en", "author": "Wilde"}, "")
	if k1 != k2 {
		t.Fatalf("expected gutenberg aliases and sorted fields to share key: %q != %q", k1, k2)
	}
	k3 := ScopedSearchCacheKey("opds-cat", "dorian gray", map[string]string{"author": "Wilde"}, "")
	if k3 == k1 {
		t.Fatalf("expected distinct scope to isolate key")
	}

	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	c, err := New(Options{
		RootDir: t.TempDir(),
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close cache: %v", err)
		}
	})

	itemKey := strings.Repeat("b", 24)
	items := []feeds.FeedItem{{WorkRef: "cat/" + itemKey, Title: "Book", DirectEPUBURL: "https://catalog.example/b.epub"}}
	if err := c.UpsertFeedItems("cat", items); err != nil {
		t.Fatalf("first UpsertFeedItems: %v", err)
	}
	idxPath := filepath.Join(c.root.Name(), "feeds", "items", "cat.json")
	past := now.Add(-10 * time.Minute)
	if err := os.Chtimes(idxPath, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	// Repeating identical items within touchThrottleInterval must skip rewriting disk file.
	now = now.Add(5 * time.Minute)
	if err := c.UpsertFeedItems("cat", items); err != nil {
		t.Fatalf("second UpsertFeedItems: %v", err)
	}
	info, err := os.Stat(idxPath)
	if err != nil {
		t.Fatalf("stat idx: %v", err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("expected unchanged UpsertFeedItems to skip disk write, mtime=%v want=%v", info.ModTime(), past)
	}
}

func TestPartitionedCacheConcurrencyAndCloseDeadline(t *testing.T) {
	c, err := New(Options{
		RootDir:  t.TempDir(),
		MaxBytes: 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 25 {
				select {
				case <-ctx.Done():
					return
				default:
				}
				feedID := fmt.Sprintf("f%d", worker%2)
				key := fmt.Sprintf("p%d", i%5)
				if _, pErr := c.PutBrowse(feedID, key, feeds.ParsedPage{
					CanonicalURL: "https://catalog.example/" + key,
					Items:        []feeds.FeedItem{{WorkRef: feedID + "/" + strings.Repeat("a", 24), Title: "T"}},
				}, "", ""); pErr != nil && !errors.Is(pErr, errCacheClosed) {
					t.Errorf("PutBrowse: %v", pErr)
				}
				_, _, _, _ = c.GetBrowse(feedID, key, time.Hour)
				if uErr := c.UpsertFeedItems(feedID, []feeds.FeedItem{{
					WorkRef:       feedID + "/" + strings.Repeat("a", 24),
					Title:         "T",
					DirectEPUBURL: "https://catalog.example/book.epub",
				}}); uErr != nil && !errors.Is(uErr, errCacheClosed) {
					t.Errorf("UpsertFeedItems: %v", uErr)
				}
				_, _ = c.ResolveFeedItemURL(feedID, strings.Repeat("a", 24))

				if tf, tmp, tErr := c.CreateTempEPUBFile(feedID); tErr == nil {
					if _, wErr := tf.Write([]byte("PK\x03\x04concurrent-epub")); wErr != nil {
						t.Errorf("Write temp: %v", wErr)
					}
					if cErr := c.CommitTempEPUB(feedID, tmp, fmt.Sprintf("%024d", i), tf, EPUBMeta{
						WorkRef:    feedID + "/" + fmt.Sprintf("%024d", i),
						SourceHost: "catalog.example",
						SizeBytes:  19,
					}); cErr != nil && !errors.Is(cErr, errCacheClosed) {
						t.Errorf("CommitTempEPUB: %v", cErr)
					}
				}
				if ef, _, ok := c.OpenEPUB(feedID, fmt.Sprintf("%024d", i)); ok {
					if closeErr := ef.Close(); closeErr != nil {
						t.Errorf("Close opened EPUB: %v", closeErr)
					}
				}
				if sErr := c.SweepOrphanTempFiles(time.Minute); sErr != nil && !errors.Is(sErr, errCacheClosed) {
					t.Errorf("SweepOrphanTempFiles: %v", sErr)
				}
				if prErr := c.Prune(); prErr != nil && !errors.Is(prErr, errCacheClosed) {
					t.Errorf("Prune: %v", prErr)
				}
			}
		}(g)
	}

	// Concurrently invoke Close mid-flight to verify no deadlock on browseMu->itemsMu->epubMu order.
	time.Sleep(20 * time.Millisecond)
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Close()
	}()

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()

	select {
	case cErr := <-closeDone:
		if cErr != nil {
			t.Fatalf("Close error: %v", cErr)
		}
	case <-ctx.Done():
		t.Fatalf("Close timed out after 5s — possible partition lock deadlock")
	}

	select {
	case <-workersDone:
	case <-ctx.Done():
		t.Fatalf("Workers timed out after Close — possible deadlock")
	}
}
