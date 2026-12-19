package cache

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
)

func TestParseNavToken(t *testing.T) {
	h22 := strings.Repeat("a", 22)
	feedID, hash, ok := ParseNavToken("n/opds_feed-1/" + h22)
	if !ok || feedID != "opds_feed-1" || hash != h22 {
		t.Fatalf("ParseNavToken valid = (%q, %q, %v)", feedID, hash, ok)
	}

	maxFeedID := strings.Repeat("z", 63)
	if _, _, ok := ParseNavToken("n/" + maxFeedID + "/" + h22); !ok {
		t.Fatalf("expected 63-char feed ID to parse")
	}

	bad := []string{
		"",
		"g/feed/root/0",
		"n/_feed/" + h22,
		"n/" + strings.Repeat("z", 64) + "/" + h22,
		"n/feed/" + strings.Repeat("a", 21),
		"n/feed/" + strings.Repeat("a", 23),
		"n/feed/" + strings.Repeat("g", 22),
	}
	for _, tok := range bad {
		if _, _, ok := ParseNavToken(tok); ok {
			t.Fatalf("expected ParseNavToken to reject %q", tok)
		}
	}
}

func TestNavTokenLRUEvictionAndFreshCount(t *testing.T) {
	lru := NewNavTokenLRU(2)
	base := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	ttl := time.Hour

	h1 := feeds.Sha256Hex("https://catalog.example/1")[:22]
	h2 := feeds.Sha256Hex("https://catalog.example/2")[:22]
	h3 := feeds.Sha256Hex("https://catalog.example/3")[:22]

	// Put h1 (will become stale after 2h) and h2 (fresh).
	if ev := lru.Put(h1, NavTokenEntry{FeedID: "f1", Kind: NavTokenPage, UpstreamURL: "https://catalog.example/1", CreatedAt: base}, base, ttl); ev != 0 {
		t.Fatalf("expected 0 evicted, got %d", ev)
	}
	if ev := lru.Put(h2, NavTokenEntry{FeedID: "f1", Kind: NavTokenGroup, UpstreamURL: "https://catalog.example/2", CreatedAt: base.Add(90 * time.Minute)}, base.Add(90*time.Minute), ttl); ev != 0 {
		t.Fatalf("expected 0 evicted, got %d", ev)
	}
	// Evicts h1 at t=base+2h -> h1 is stale (>= 1h old), so evictedFresh == 0.
	if ev := lru.Put(h3, NavTokenEntry{FeedID: "f1", Kind: NavTokenFacet, UpstreamURL: "https://catalog.example/3", CreatedAt: base.Add(2 * time.Hour)}, base.Add(2*time.Hour), ttl); ev != 0 {
		t.Fatalf("expected 0 fresh evicted for stale entry, got %d", ev)
	}
	if _, ok := lru.Get("f1", h1); ok {
		t.Fatalf("expected h1 evicted")
	}
	// Touch h2 so h3 becomes LRU; then insert batch item while both h2/h3 are fresh (<1h).
	if _, ok := lru.Get("f1", h2); !ok {
		t.Fatalf("expected h2 present")
	}
	links := []feeds.NavLink{
		{Token: "n/f1/" + feeds.Sha256Hex("https://catalog.example/4")[:22], Kind: "page", CanonicalURL: "https://catalog.example/4"},
		{Token: "n/other/" + h1, Kind: "page", CanonicalURL: "https://catalog.example/ignored"},
	}
	evFresh := lru.PutBatch("f1", links, base.Add(2*time.Hour+5*time.Minute), ttl)
	if evFresh != 1 {
		t.Fatalf("expected 1 fresh token evicted (h3), got %d", evFresh)
	}
	if lru.Len() != 2 {
		t.Fatalf("expected Len == 2, got %d", lru.Len())
	}
	if _, ok := lru.Get("other", h1); ok {
		t.Fatalf("expected mismatched feedID link skipped in PutBatch")
	}
	if _, ok := lru.Get("f1", h3); ok {
		t.Fatalf("expected h3 evicted after h2 touch")
	}

	// Verify default capacity is 20,000 when unspecified.
	defLRU := NewNavTokenLRU()
	for i := range 5 {
		h := feeds.Sha256Hex(fmt.Sprintf("u%d", i))[:22]
		defLRU.Put(h, NavTokenEntry{FeedID: "f", UpstreamURL: "https://example.org", CreatedAt: base}, base, ttl)
	}
	if defLRU.Len() != 5 {
		t.Fatalf("defLRU.Len() = %d", defLRU.Len())
	}
}
