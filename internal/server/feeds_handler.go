package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

type httpFailure struct {
	status     int
	code       string
	message    string
	retryAfter int
}

func (f *httpFailure) Error() string {
	return f.message
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	setWriteDeadline(w, metadataWriteDeadline)

	node, cursor, ok := parseBrowseQuery(r.URL.RawQuery)
	if !ok {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Malformed browse query parameters.")
		return
	}
	if !s.cfg.EnableFeeds {
		s.handleOfflineBrowse(w, r, node, cursor)
		return
	}
	if node == "" {
		if cursor != "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for root browse.")
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=300")
		writeJSONBytes(w, r, http.StatusOK, s.rootBrowseJSON)
		return
	}
	if node == "samples" {
		if cursor != "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for samples.")
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=300")
		writeJSONBytes(w, r, http.StatusOK, s.sampleBrowseJSON)
		return
	}
	if !isValidBrowseNodeID(node) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid browse node identifier.")
		return
	}
	feedCfg, exists := s.feedsByID[node]
	if !exists {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}
	s.handleFeedBrowse(w, r, feedCfg, cursor)
}

func (s *Server) handleOfflineBrowse(w http.ResponseWriter, r *http.Request, node, cursor string) {
	if cursor != "" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for this browse view.")
		return
	}
	if node != "" {
		if !isValidBrowseNodeID(node) {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid browse node identifier.")
			return
		}
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	writeJSONBytes(w, r, http.StatusOK, s.sampleBrowseJSON)
}

func (s *Server) handleFeedBrowse(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, cursor string) {
	if feed.Format == config.FormatGutenbergOPDS {
		start, err := feeds.ParseGutenbergCursor(cursor)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
			return
		}
		s.serveGutenbergBrowse(w, r, feed, start)
		return
	}
	offset, err := feeds.ParseOffsetCursor(cursor)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
		return
	}
	s.serveGenericFeedBrowse(w, r, feed, offset)
}

func (s *Server) serveGutenbergBrowse(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, start int) {
	pageKey := "p" + strconv.Itoa(start)
	cached, meta, fresh, hit := s.cache.GetBrowse(feed.ID, pageKey, s.cfg.FeedFreshTTL)
	wantRefresh := s.effectiveNoCache(r, fresh, hit, meta.FetchedAt)

	if hit && fresh && !wantRefresh {
		s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(cached.Items), cached.NextCursor, s.remainingTTLHeader(meta.FetchedAt))
		return
	}

	pageURL, err := feeds.BuildGutenbergPageURL(feed.FeedURL, start)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Invalid configured feed URL.")
		return
	}
	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":"+pageKey, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshFeedPage(sfCtx, feed, pageKey, pageURL, meta, hit, wantRefresh, func(body []byte) (feeds.ParsedPage, error) {
			return feeds.ParseGutenbergOPDS(body, start)
		})
	})
	if fail != nil {
		if hit {
			s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(cached.Items), cached.NextCursor, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(page.Items), page.NextCursor, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) serveGenericFeedBrowse(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, offset int) {
	const pageKey = "index"
	cached, meta, fresh, hit := s.cache.GetBrowse(feed.ID, pageKey, s.cfg.FeedFreshTTL)
	wantRefresh := s.effectiveNoCache(r, fresh, hit, meta.FetchedAt)

	if hit && fresh && !wantRefresh {
		slice, next := feeds.SliceGenericPage(cached.Items, offset)
		s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(slice), next, s.remainingTTLHeader(meta.FetchedAt))
		return
	}

	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":"+pageKey, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshFeedPage(sfCtx, feed, pageKey, feed.FeedURL, meta, hit, wantRefresh, func(body []byte) (feeds.ParsedPage, error) {
			items, parseErr := feeds.ParseGenericFeed(feed.ID, feed.FeedURL, body, feed.AllowedHostSet)
			if parseErr != nil {
				return feeds.ParsedPage{}, parseErr
			}
			if err := s.cache.UpsertFeedItems(feed.ID, items); err != nil {
				return feeds.ParsedPage{}, err
			}
			return feeds.ParsedPage{SchemaVersion: 1, Items: items}, nil
		})
	})
	if fail != nil {
		if hit {
			slice, next := feeds.SliceGenericPage(cached.Items, offset)
			s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(slice), next, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	slice, next := feeds.SliceGenericPage(page.Items, offset)
	s.writeBrowseResponse(w, r, feedItemsToBrowseNodes(slice), next, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) refreshFeedPage(
	sfCtx context.Context,
	feed config.FeedConfig,
	pageKey string,
	targetURL string,
	prevMeta cache.FeedMeta,
	hasCached bool,
	wantRefresh bool,
	parseFn func([]byte) (feeds.ParsedPage, error),
) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againMeta, againFresh, againHit := s.cache.GetBrowse(feed.ID, pageKey, s.cfg.FeedFreshTTL); againHit && againFresh {
			return again, againMeta, nil
		}
	}
	if err := acquireUpstreamSlotAndQuota(sfCtx, s.feedSem, s.feedGlobalLimiter, "Feed upstream rate limit exceeded."); err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	defer s.feedSem.Release()

	cond := upstream.ConditionalHeaders{}
	if hasCached {
		cond.ETag = prevMeta.ETag
		cond.LastModified = prevMeta.LastModified
	}
	res, err := s.upstream.FetchFeed(sfCtx, targetURL, feed.AllowedHostSet, cond)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, mapUpstreamError(err)
	}
	if res.NotModified && hasCached {
		if page, meta, ok := s.touchCachedFeed304(feed.ID, pageKey, res.ETag, res.LastModified); ok {
			return page, meta, nil
		}
	}
	parsed, err := parseFn(res.Body)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream feed returned invalid XML."}
	}
	meta, err := s.cache.PutBrowse(feed.ID, pageKey, parsed, res.ETag, res.LastModified)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to persist feed cache."}
	}
	return parsed, meta, nil
}

func (s *Server) touchCachedFeed304(feedID, pageKey, etag, lastModified string) (feeds.ParsedPage, cache.FeedMeta, bool) {
	updatedMeta, err := s.cache.TouchBrowseConditional(feedID, pageKey, etag, lastModified)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, false
	}
	cachedPage, _, _, ok := s.cache.GetBrowse(feedID, pageKey, s.cfg.FeedFreshTTL)
	return cachedPage, updatedMeta, ok
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	setWriteDeadline(w, metadataWriteDeadline)

	query, cursor, ok := parseSearchQuery(r.URL.RawQuery)
	if !ok {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid search query parameters.")
		return
	}
	if !s.cfg.EnableFeeds || !s.cfg.HasGutenbergSearch {
		if cursor != "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for this search view.")
			return
		}
		localMatches := s.collectLocalAndCachedSearchMatches(query)
		s.writeBrowseResponse(w, r, localMatches, "", "private, max-age=300")
		return
	}
	s.handleGutenbergSearch(w, r, query, cursor)
}

func (s *Server) handleGutenbergSearch(w http.ResponseWriter, r *http.Request, query, cursor string) {
	start, err := feeds.ParseGutenbergCursor(cursor)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
		return
	}
	canonicalCursor := ""
	if start > 1 {
		canonicalCursor = "p" + strconv.Itoa(start)
	}
	cacheKey := cache.SearchCacheKey(query, canonicalCursor)
	entry, fresh, hit := s.searchCache.Get(cacheKey, s.cfg.FeedFreshTTL)
	wantRefresh := s.effectiveNoCache(r, fresh, hit, entry.FetchedAt)

	if hit && fresh && !wantRefresh {
		nodes := s.mergeSearchPageNodes(query, start, entry.Page.Items)
		s.writeBrowseResponse(w, r, nodes, entry.Page.NextCursor, s.remainingTTLHeader(entry.FetchedAt))
		return
	}

	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "search:"+cacheKey, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshSearchPage(sfCtx, query, start, cacheKey, wantRefresh)
	})
	if fail != nil {
		if hit {
			nodes := s.mergeSearchPageNodes(query, start, entry.Page.Items)
			s.writeBrowseResponse(w, r, nodes, entry.Page.NextCursor, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	nodes := s.mergeSearchPageNodes(query, start, page.Items)
	s.writeBrowseResponse(w, r, nodes, page.NextCursor, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) refreshSearchPage(sfCtx context.Context, query string, start int, cacheKey string, wantRefresh bool) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againFresh, againHit := s.searchCache.Get(cacheKey, s.cfg.FeedFreshTTL); againHit && againFresh {
			return again.Page, cache.FeedMeta{FetchedAt: again.FetchedAt}, nil
		}
	}
	if err := acquireUpstreamSlotAndQuota(sfCtx, s.feedSem, s.feedGlobalLimiter, "Feed upstream rate limit exceeded."); err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	defer s.feedSem.Release()

	searchURL := feeds.BuildGutenbergSearchURL(query, start)
	gutenbergAllowed := map[string]struct{}{"www.gutenberg.org": {}}
	res, err := s.upstream.FetchFeed(sfCtx, searchURL, gutenbergAllowed, upstream.ConditionalHeaders{})
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, mapUpstreamError(err)
	}
	parsed, err := feeds.ParseGutenbergOPDS(res.Body, start)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream search returned invalid XML."}
	}
	stored := s.searchCache.Put(cacheKey, parsed)
	return stored.Page, cache.FeedMeta{FetchedAt: stored.FetchedAt}, nil
}

type sfPageResult struct {
	page      feeds.ParsedPage
	fetchedAt time.Time
}

func (s *Server) fetchOrFallbackBrowsePage(
	r *http.Request,
	sfKey string,
	wantRefresh bool,
	workFn func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error),
) (feeds.ParsedPage, time.Time, *httpFailure) {
	if fail := s.checkCallerAndGlobalPeek(r, s.feedGlobalLimiter); fail != nil {
		return feeds.ParsedPage{}, time.Time{}, fail
	}
	if wantRefresh {
		sfKey += ":refresh"
	}

	ch := s.feedFlight.DoChan(sfKey, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(s.bgCtx, s.cfg.FeedUpstreamTimeout)
		defer cancel()

		page, meta, err := workFn(sfCtx)
		if err != nil {
			return nil, err
		}
		return sfPageResult{page: page, fetchedAt: meta.FetchedAt}, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			var f *httpFailure
			if errors.As(res.Err, &f) {
				return feeds.ParsedPage{}, time.Time{}, f
			}
			return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream feed request failed."}
		}
		okRes, ok := res.Val.(sfPageResult)
		if !ok {
			return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Unexpected internal feed result."}
		}
		return okRes.page, okRes.fetchedAt, nil
	case <-r.Context().Done():
		return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusGatewayTimeout, code: "upstream_timeout", message: "Request canceled."}
	}
}

func acquireUpstreamSlotAndQuota(sfCtx context.Context, sem *limiter.Semaphore, gl *limiter.GlobalLimiter, rateMsg string) error {
	if err := sem.Acquire(sfCtx); err != nil {
		return mapUpstreamError(err)
	}
	if gl != nil {
		if ok, retry := gl.Allow(); !ok {
			sem.Release()
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: rateMsg, retryAfter: retry}
		}
	}
	return nil
}

func (s *Server) checkCallerAndGlobalPeek(r *http.Request, globalLim *limiter.GlobalLimiter) *httpFailure {
	if fail := s.allowCallerLimiter(r); fail != nil {
		return fail
	}
	if globalLim != nil {
		if ok, retry := globalLim.Peek(); !ok {
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "Upstream rate limit exceeded.", retryAfter: retry}
		}
	}
	return nil
}

func (s *Server) allowCallerLimiter(r *http.Request) *httpFailure {
	userID := strings.TrimSpace(r.Header.Get("X-LongMorse-User-Id"))
	isAnon := userID == "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-LongMorse-Role")), "anonymous")
	if isAnon {
		if s.anonLimiter == nil {
			return nil
		}
		if ok, retry := s.anonLimiter.Allow(); !ok {
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "Anonymous upstream rate limit exceeded.", retryAfter: retry}
		}
		return nil
	}
	if s.userLimiter == nil {
		return nil
	}
	if ok, retry := s.userLimiter.Allow(userID); !ok {
		return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "User upstream rate limit exceeded.", retryAfter: retry}
	}
	return nil
}

func (s *Server) effectiveNoCache(r *http.Request, fresh, hit bool, fetchedAt time.Time) bool {
	if !hasNoCacheDirective(r.Header.Values("Cache-Control")) {
		return false
	}
	if !hit || !fresh {
		return true
	}
	userID := strings.TrimSpace(r.Header.Get("X-LongMorse-User-Id"))
	isAnon := userID == "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-LongMorse-Role")), "anonymous")
	if isAnon {
		return false
	}
	return s.now().UTC().Sub(fetchedAt) >= s.cfg.FeedMinRefreshInterval
}

func (s *Server) remainingTTLHeader(fetchedAt time.Time) string {
	remaining := s.cfg.FeedFreshTTL - s.now().UTC().Sub(fetchedAt)
	sec := max(0, int(remaining.Seconds()))
	return "private, max-age=" + strconv.Itoa(sec)
}

func (s *Server) mergeSearchPageNodes(query string, start int, remoteItems []feeds.FeedItem) []BrowseNode {
	remoteNodes := feedItemsToBrowseNodes(remoteItems)
	if start != 1 {
		return remoteNodes
	}
	localNodes := s.collectLocalAndCachedSearchMatches(query)
	out := make([]BrowseNode, 0, len(localNodes)+len(remoteNodes))
	seen := make(map[string]struct{}, len(localNodes)+len(remoteNodes))
	for _, n := range localNodes {
		seen[n.ID] = struct{}{}
		out = append(out, n)
	}
	for _, n := range remoteNodes {
		if _, dup := seen[n.ID]; dup {
			continue
		}
		seen[n.ID] = struct{}{}
		out = append(out, n)
	}
	return out
}

func (s *Server) collectLocalAndCachedSearchMatches(query string) []BrowseNode {
	qLower := strings.ToLower(query)
	libTrue := true
	out := make([]BrowseNode, 0)
	seen := make(map[string]struct{})

	for _, entry := range s.samplesList {
		if !matchesSubstring(qLower, entry.Title, entry.Subtitle, entry.ID) {
			continue
		}
		seen[entry.ID] = struct{}{}
		out = append(out, BrowseNode{
			ID:               entry.ID,
			Kind:             "unit",
			Title:            entry.Title,
			Subtitle:         entry.Subtitle,
			WorkID:           entry.ID,
			WorkTitle:        entry.Title,
			Language:         entry.Language,
			ContentType:      "application/epub+zip",
			ByteSizeEstimate: entry.ByteSizeEstimate,
			LibraryEntry:     &libTrue,
			Acquisition:      "download",
		})
	}
	if !s.cfg.EnableFeeds || s.cache == nil {
		return out
	}
	return s.appendCachedGenericSearchMatches(qLower, seen, out)
}

func (s *Server) appendCachedGenericSearchMatches(qLower string, seen map[string]struct{}, out []BrowseNode) []BrowseNode {
	for _, f := range s.cfg.Feeds {
		if f.Format != config.FormatAtomRSS {
			continue
		}
		for _, item := range s.cache.GetCachedBrowseItemsReadOnly(f.ID) {
			if _, dup := seen[item.WorkRef]; dup {
				continue
			}
			if matchesSubstring(qLower, item.Title, item.Subtitle, item.WorkRef) {
				seen[item.WorkRef] = struct{}{}
				out = append(out, feedItemToBrowseNode(item))
			}
		}
	}
	return out
}

func matchesSubstring(qLower string, fields ...string) bool {
	for _, f := range fields {
		if f != "" && strings.Contains(strings.ToLower(f), qLower) {
			return true
		}
	}
	return false
}

func feedItemsToBrowseNodes(items []feeds.FeedItem) []BrowseNode {
	nodes := make([]BrowseNode, 0, len(items))
	for _, item := range items {
		nodes = append(nodes, feedItemToBrowseNode(item))
	}
	return nodes
}

func feedItemToBrowseNode(item feeds.FeedItem) BrowseNode {
	libTrue := true
	return BrowseNode{
		ID:               item.WorkRef,
		Kind:             "unit",
		Title:            item.Title,
		Subtitle:         item.Subtitle,
		WorkID:           item.WorkRef,
		WorkTitle:        item.Title,
		Language:         item.Language,
		ContentType:      "application/epub+zip",
		ByteSizeEstimate: item.ByteSizeEstimate,
		LibraryEntry:     &libTrue,
		Acquisition:      "download",
	}
}

func (s *Server) writeBrowseResponse(w http.ResponseWriter, r *http.Request, nodes []BrowseNode, nextCursor, cacheControl string) {
	if nodes == nil {
		nodes = make([]BrowseNode, 0)
	}
	body, err := json.Marshal(BrowseResponse{
		Nodes:      nodes,
		NextCursor: nextCursor,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "internal_error", "Failed to encode browse response.")
		return
	}
	w.Header().Set("Cache-Control", cacheControl)
	writeJSONBytes(w, r, http.StatusOK, body)
}

func parseSearchQuery(rawQuery string) (string, string, bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", false
	}
	for k, vals := range values {
		if (k != "q" && k != "cursor") || len(vals) > 1 {
			return "", "", false
		}
	}
	q := strings.TrimSpace(values.Get("q"))
	if !validSearchQuery(q) {
		return "", "", false
	}
	return q, values.Get("cursor"), true
}

func validSearchQuery(q string) bool {
	if !utf8.ValidString(q) {
		return false
	}
	count := 0
	for _, r := range q {
		if r < 0x20 || r == 0x7f {
			return false
		}
		count++
	}
	return count >= 1 && count <= 200
}

func hasNoCacheDirective(values []string) bool {
	for _, raw := range values {
		for _, directive := range splitCacheControlDirectives(raw) {
			if strings.EqualFold(strings.TrimSpace(directive), "no-cache") {
				return true
			}
		}
	}
	return false
}

func splitCacheControlDirectives(raw string) []string {
	var directives []string
	start := 0
	inQuotes := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuotes && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && ch == ',' {
			directives = append(directives, raw[start:i])
			start = i + 1
		}
	}
	return append(directives, raw[start:])
}

func mapUpstreamError(err error) *httpFailure {
	if upstream.IsTimeout(err) {
		return &httpFailure{status: http.StatusGatewayTimeout, code: "upstream_timeout", message: "Upstream request timed out."}
	}
	return &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream request failed."}
}

func writeFailureError(w http.ResponseWriter, r *http.Request, fail *httpFailure) {
	if fail.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(fail.retryAfter))
	}
	writeJSONError(w, r, fail.status, fail.code, fail.message)
}
