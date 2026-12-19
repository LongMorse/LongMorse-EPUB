package cache

import (
	"regexp"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
)

const (
	// MaxNavTokens bounds the in-memory OPDS 2.0 navigation/facet/cursor token LRU.
	MaxNavTokens = 20000
)

// NavTokenKind classifies what a navigation token points to (informational).
type NavTokenKind string

const (
	NavTokenPage   NavTokenKind = "page"
	NavTokenGroup  NavTokenKind = "group"
	NavTokenFacet  NavTokenKind = "facet"
	NavTokenCursor NavTokenKind = "cursor"
)

var navTokenRe = regexp.MustCompile(`^n/([a-z0-9][a-z0-9_-]{0,62})/([0-9a-f]{22})$`)

// NavTokenEntry maps a short token back to its canonical upstream OPDS 2.0 URL.
type NavTokenEntry struct {
	FeedID      string
	Kind        NavTokenKind
	UpstreamURL string
	CreatedAt   time.Time
}

// ParseNavToken parses "n/<feedID>/<22hex>" into (feedID, hash22, true).
func ParseNavToken(token string) (string, string, bool) {
	m := navTokenRe.FindStringSubmatch(token)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// NavTokenLRU caches ephemeral navigation, group, facet, and cursor token targets in RAM.
type NavTokenLRU struct {
	lru *lruCache[string, NavTokenEntry]
}

// NewNavTokenLRU constructs a bounded NavTokenLRU capped at maxEntries (defaults to MaxNavTokens).
func NewNavTokenLRU(maxEntries ...int) *NavTokenLRU {
	limit := MaxNavTokens
	if len(maxEntries) > 0 && maxEntries[0] > 0 {
		limit = maxEntries[0]
	}
	return &NavTokenLRU{
		lru: newLRUCache[string, NavTokenEntry](limit, 0, nil),
	}
}

// Get returns the cached token entry for (feedID, hash22), updating its recency.
func (n *NavTokenLRU) Get(feedID, hash22 string) (NavTokenEntry, bool) {
	return n.lru.get(feedID+"/"+hash22, true)
}

// Put stores one token entry and returns how many fresh entries (< freshTTL) were evicted.
func (n *NavTokenLRU) Put(hash22 string, entry NavTokenEntry, now time.Time, freshTTL time.Duration) int {
	evictedFresh := 0
	n.lru.put(entry.FeedID+"/"+hash22, entry, func(_ string, evicted NavTokenEntry) {
		if freshTTL > 0 && now.Sub(evicted.CreatedAt) < freshTTL {
			evictedFresh++
		}
	})
	return evictedFresh
}

// PutBatch stores all NavLinks belonging to feedID and returns the count of evicted fresh tokens.
func (n *NavTokenLRU) PutBatch(feedID string, links []feeds.NavLink, now time.Time, freshTTL time.Duration) int {
	evictedFresh := 0
	for _, ln := range links {
		tokFeedID, hash22, ok := ParseNavToken(ln.Token)
		if !ok || tokFeedID != feedID || ln.CanonicalURL == "" {
			continue
		}
		evictedFresh += n.Put(hash22, NavTokenEntry{
			FeedID:      feedID,
			Kind:        NavTokenKind(ln.Kind),
			UpstreamURL: ln.CanonicalURL,
			CreatedAt:   now.UTC(),
		}, now, freshTTL)
	}
	return evictedFresh
}

// Len reports the number of currently tracked navigation tokens.
func (n *NavTokenLRU) Len() int {
	return n.lru.len()
}
