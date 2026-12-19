package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/opds2"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	maxSearchQueryRunes = 200
	maxSearchFields     = 8
	maxSearchFieldRunes = 256
)

var (
	opds2NavTokenRe    = regexp.MustCompile(`^n/([a-z0-9][a-z0-9_-]{0,62})/([0-9a-f]{22})$`)
	opds2InlineGroupRe = regexp.MustCompile(`^g/([a-z0-9][a-z0-9_-]{0,62})/(root|n_[0-9a-f]{22})/([0-9]+)$`)
	fieldParamNameRe   = regexp.MustCompile(`^[a-zA-Z0-9_]{1,32}$`)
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

type parsedSearchQuery struct {
	Q      string
	Scope  string
	Fields map[string]string
	Cursor string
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
		s.serveRootBrowse(w, r)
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
	if m := opds2NavTokenRe.FindStringSubmatch(node); m != nil {
		s.serveOPDS2NavToken(w, r, m[1], m[2], cursor)
		return
	}
	if m := opds2InlineGroupRe.FindStringSubmatch(node); m != nil {
		s.serveOPDS2InlineGroup(w, r, m[1], m[2], m[3], cursor)
		return
	}
	if ids, ok := feeds.ParseGutenbergGroupID(node); ok {
		s.serveGutenbergEditionGroup(w, r, ids, cursor)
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

func (s *Server) serveRootBrowse(w http.ResponseWriter, r *http.Request) {
	nodes := buildRootGroups(s.cfg.Feeds)
	searchCaps, hasUnloadedOPDS2 := s.buildRootSearchCapabilities()

	cacheControl := "private, max-age=300"
	if hasUnloadedOPDS2 {
		if !s.bootWarmDone.Load() {
			cacheControl = "private, no-cache"
		} else {
			cacheControl = "private, max-age=30"
		}
	}
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:  nodes,
		Search: searchCaps,
	}, cacheControl)
}

func (s *Server) buildRootSearchCapabilities() (*BrowseSearchCapabilities, bool) {
	var scopes []BrowseSearchScope
	if s.cfg.HasGutenbergSearch {
		scopes = append(scopes, BrowseSearchScope{
			ID:    "gutenberg",
			Label: "Project Gutenberg",
		})
	}

	seenTemplates := make(map[string]struct{})
	hasUnloaded := false
	for _, f := range s.cfg.Feeds {
		if f.Format != config.FormatOPDS2 {
			continue
		}
		entry := s.getOrLoadRootDesc(f.ID)
		if entry.state == rootDescUnloaded {
			hasUnloaded = true
			continue
		}
		if entry.state != rootDescSearchable || entry.desc == nil {
			continue
		}
		if _, dup := seenTemplates[entry.desc.CanonicalTemplateURL]; dup {
			continue
		}
		seenTemplates[entry.desc.CanonicalTemplateURL] = struct{}{}
		scopes = append(scopes, BrowseSearchScope{
			ID:     f.ID,
			Label:  truncateUTF8Runes(f.Title, 128),
			Fields: convertSearchFields(entry.desc.Fields),
		})
	}
	if len(scopes) == 0 {
		return nil, hasUnloaded
	}
	return &BrowseSearchCapabilities{
		Supported:   true,
		ActiveScope: scopes[0].ID,
		Scopes:      scopes,
	}, hasUnloaded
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
	if feed.Format == config.FormatOPDS2 {
		s.serveOPDS2FeedRootOrCursor(w, r, feed, cursor)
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
	searchCaps := &BrowseSearchCapabilities{
		Supported:   true,
		ActiveScope: "gutenberg",
		Scopes:      []BrowseSearchScope{{ID: "gutenberg", Label: "Project Gutenberg"}},
	}

	if hit && fresh && !wantRefresh {
		s.writeFullBrowseResponse(w, r, BrowseResponse{
			Nodes:      convertFeedBrowseNodes(feeds.BuildGutenbergBrowseNodes(cached.Items)),
			NextCursor: cached.NextCursor,
			Search:     searchCaps,
		}, s.remainingTTLHeader(meta.FetchedAt))
		return
	}

	pageURL, err := feeds.BuildGutenbergPageURL(feed.FeedURL, start)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Invalid configured feed URL.")
		return
	}
	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":"+pageKey, pageURL, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshFeedPage(sfCtx, r.Context(), feed, pageKey, pageURL, meta, hit, wantRefresh, upstream.AcceptXML, func(body []byte, _ string) (feeds.ParsedPage, error) {
			return feeds.ParseGutenbergOPDS(body, start)
		})
	})
	if fail != nil {
		if hit {
			s.writeFullBrowseResponse(w, r, BrowseResponse{
				Nodes:      convertFeedBrowseNodes(feeds.BuildGutenbergBrowseNodes(cached.Items)),
				NextCursor: cached.NextCursor,
				Search:     searchCaps,
			}, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:      convertFeedBrowseNodes(feeds.BuildGutenbergBrowseNodes(page.Items)),
		NextCursor: page.NextCursor,
		Search:     searchCaps,
	}, s.remainingTTLHeader(fetchedAt))
}

type gutenbergCacheSlot struct {
	id          string
	cached      feeds.ParsedPage
	meta        cache.FeedMeta
	fresh       bool
	hit         bool
	wantRefresh bool
}

func (s *Server) preflightGutenbergEditionGroup(w http.ResponseWriter, r *http.Request, ids []string) ([]gutenbergCacheSlot, bool) {
	slots := make([]gutenbergCacheSlot, 0, len(ids))
	anyFetchNeeded := false
	allCached := true
	for _, id := range ids {
		cached, meta, fresh, hit := s.cache.GetBrowse("gutenberg-detail", "b"+id, s.cfg.FeedFreshTTL)
		wantRefresh := s.effectiveNoCache(r, fresh, hit, meta.FetchedAt)
		if !hit || !fresh || wantRefresh {
			anyFetchNeeded = true
		}
		if !hit {
			allCached = false
		}
		slots = append(slots, gutenbergCacheSlot{
			id:          id,
			cached:      cached,
			meta:        meta,
			fresh:       fresh,
			hit:         hit,
			wantRefresh: wantRefresh,
		})
	}
	if !anyFetchNeeded {
		return slots, true
	}
	const route = "/v1/browse"
	if state, remSec, trigStatus := s.cooldown.Peek("www.gutenberg.org"); state == cooldownActive || state == cooldownProbeWait {
		if !allCached {
			writeFailureError(w, r, cooldownFailure(trigStatus, remSec))
			return nil, false
		}
		return slots, true
	}
	if fail := s.checkCallerAndGlobalPeek(r, s.feedGlobalLimiter, "feed_global", route); fail != nil {
		writeFailureError(w, r, fail)
		return nil, false
	}
	return slots, true
}

func fallbackGutenbergUnitNode(bookID string) feeds.BrowseNode {
	libTrue := true
	workRef := "gutenberg/" + bookID
	return feeds.BrowseNode{
		ID:            workRef,
		Kind:          "unit",
		Title:         "Project Gutenberg #" + bookID,
		WorkID:        workRef,
		WorkTitle:     "Project Gutenberg #" + bookID,
		EditionDetail: "PG #" + bookID + " · Details unavailable",
		LibraryEntry:  &libTrue,
		Acquisition:   "download",
	}
}

func (s *Server) resolveGutenbergCacheSlot(r *http.Request, sl gutenbergCacheSlot) ([]feeds.BrowseNode, time.Time, bool, *httpFailure) {
	if sl.hit && sl.fresh && !sl.wantRefresh {
		return sl.cached.Nodes, sl.meta.FetchedAt, false, nil
	}
	sfKey := "gutenberg-detail:" + sl.id
	if sl.wantRefresh {
		sfKey += ":refresh"
	}
	ch := s.feedFlight.DoChan(sfKey, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(s.bgCtx, s.cfg.FeedUpstreamTimeout)
		defer cancel()
		page, meta, err := s.refreshGutenbergDetailPage(sfCtx, r.Context(), sl.id, sl.wantRefresh)
		if err != nil {
			return nil, err
		}
		return sfPageResult{page: page, fetchedAt: meta.FetchedAt}, nil
	})

	var page feeds.ParsedPage
	var fetchedAt time.Time
	var fetchFail *httpFailure
	select {
	case res := <-ch:
		page, fetchedAt, fetchFail = extractSFPageResult(res.Val, res.Err)
	case <-r.Context().Done():
		fetchFail = &httpFailure{status: http.StatusGatewayTimeout, code: "upstream_timeout", message: "Request canceled."}
	}

	if fetchFail == nil {
		return page.Nodes, fetchedAt, false, nil
	}
	if sl.hit {
		return sl.cached.Nodes, time.Time{}, true, nil
	}
	return []feeds.BrowseNode{fallbackGutenbergUnitNode(sl.id)}, time.Time{}, false, fetchFail
}

func (s *Server) collectGutenbergEditionGroupNodes(r *http.Request, slots []gutenbergCacheSlot) (nodes []feeds.BrowseNode, minFetchedAt time.Time, hasMinTime bool, anyStale bool, firstFail *httpFailure) {
	successCount := 0
	minFetchedAt = s.now().UTC()
	for _, sl := range slots {
		slotNodes, fetchedAt, stale, fail := s.resolveGutenbergCacheSlot(r, sl)
		nodes = append(nodes, slotNodes...)
		if fail != nil {
			if firstFail == nil {
				firstFail = fail
			}
			continue
		}
		successCount++
		if stale {
			anyStale = true
		} else if !hasMinTime || fetchedAt.Before(minFetchedAt) {
			minFetchedAt = fetchedAt
			hasMinTime = true
		}
	}
	if successCount > 0 {
		firstFail = nil
	}
	return nodes, minFetchedAt, hasMinTime, anyStale, firstFail
}

func (s *Server) serveGutenbergEditionGroup(w http.ResponseWriter, r *http.Request, ids []string, cursor string) {
	if !s.cfg.HasGutenbergSearch {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}
	if cursor != "" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for this edition group.")
		return
	}
	slots, ok := s.preflightGutenbergEditionGroup(w, r, ids)
	if !ok {
		return
	}
	resultNodes, minFetchedAt, hasMinTime, anyStale, allFailed := s.collectGutenbergEditionGroupNodes(r, slots)
	if allFailed != nil {
		writeFailureError(w, r, allFailed)
		return
	}

	slices.SortStableFunc(resultNodes, func(a, b feeds.BrowseNode) int {
		return cmp.Compare(b.Downloads, a.Downloads)
	})
	cacheControl := "private, no-store"
	if !anyStale && hasMinTime {
		cacheControl = s.remainingTTLHeader(minFetchedAt)
	}
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes: convertFeedBrowseNodes(resultNodes),
		Search: &BrowseSearchCapabilities{
			Supported:   true,
			ActiveScope: "gutenberg",
			Scopes:      []BrowseSearchScope{{ID: "gutenberg", Label: "Project Gutenberg"}},
		},
	}, cacheControl)
}

func finishGutenbergProbe(state cooldownState, finishProbe func(bool), ok bool) {
	if state == cooldownProbe && finishProbe != nil {
		finishProbe(ok)
	}
}

func (s *Server) refreshGutenbergDetailPage(sfCtx, reqCtx context.Context, bookID string, wantRefresh bool) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againMeta, againFresh, againHit := s.cache.GetBrowse("gutenberg-detail", "b"+bookID, s.cfg.FeedFreshTTL); againHit && againFresh {
			return again, againMeta, nil
		}
	}
	state, retrySec, trigStatus, finishProbe := s.cooldown.Check("www.gutenberg.org")
	if state == cooldownActive || state == cooldownProbeWait {
		return feeds.ParsedPage{}, cache.FeedMeta{}, cooldownFailure(trigStatus, retrySec)
	}

	const route = "/v1/browse"
	if err := acquireUpstreamSlotAndQuotaWithObs(sfCtx, s.logger, s.feedSem, s.feedGlobalLimiter, "feed_global", "feed_concurrency", route, "Feed upstream rate limit exceeded."); err != nil {
		finishGutenbergProbe(state, finishProbe, false)
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	defer s.feedSem.Release()

	detailURL := feeds.BuildGutenbergDetailURL(bookID)
	res, err := s.upstream.FetchFeed(sfCtx, detailURL, map[string]struct{}{"www.gutenberg.org": {}}, upstream.ConditionalHeaders{})
	finishGutenbergProbe(state, finishProbe, err == nil)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, s.mapUpstreamErrorWithObs(reqCtx, detailURL, route, err)
	}
	detail, err := feeds.ParseGutenbergDetailOPDS(bookID, res.Body)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream detail returned invalid XML."}
	}
	var detailNodes []feeds.BrowseNode
	if node, ok := feeds.DetailToBrowseNode(detail); ok {
		detailNodes = []feeds.BrowseNode{node}
	}
	page := feeds.ParsedPage{SchemaVersion: 1, Items: []feeds.FeedItem{}, Nodes: detailNodes}
	storedMeta, err := s.cache.PutBrowse("gutenberg-detail", "b"+bookID, page, res.ETag, res.LastModified)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to persist book detail cache."}
	}
	return page, storedMeta, nil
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

	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":"+pageKey, feed.FeedURL, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshFeedPage(sfCtx, r.Context(), feed, pageKey, feed.FeedURL, meta, hit, wantRefresh, upstream.AcceptXML, func(body []byte, _ string) (feeds.ParsedPage, error) {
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

func (s *Server) serveOPDS2FeedRootOrCursor(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, cursor string) {
	if cursor != "" {
		cFeed, cHash, ok := cache.ParseNavToken(cursor)
		if !ok || cFeed != feed.ID {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
			return
		}
		s.serveOPDS2PageByToken(w, r, feed, cHash)
		return
	}
	s.serveOPDS2PageByKey(w, r, feed, "root", feed.FeedURL, true)
}

func (s *Server) serveOPDS2NavToken(w http.ResponseWriter, r *http.Request, feedID, hash22, cursor string) {
	feed, ok := s.feedsByID[feedID]
	if !ok || feed.Format != config.FormatOPDS2 {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}
	if cursor != "" {
		cFeed, cHash, valid := cache.ParseNavToken(cursor)
		if !valid || cFeed != feedID {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
			return
		}
		hash22 = cHash
	}
	s.serveOPDS2PageByToken(w, r, feed, hash22)
}

func (s *Server) serveOPDS2PageByToken(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, hash22 string) {
	pageKey := "n_" + hash22
	var targetURL string
	if entry, ok := s.navTokens.Get(feed.ID, hash22); ok {
		targetURL = entry.UpstreamURL
	}
	s.serveOPDS2PageByKey(w, r, feed, pageKey, targetURL, false)
}

func (s *Server) serveOPDS2PageByKey(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, pageKey, targetURL string, isRoot bool) {
	cached, meta, fresh, hit := s.cache.GetBrowse(feed.ID, pageKey, s.cfg.FeedFreshTTL)
	if hit {
		if isRoot {
			s.recordRootDescriptor(feed.ID, cached.Search)
		}
		s.rehydrateOPDS2PageTokens(feed.ID, pageKey, cached)
	}
	wantRefresh := s.effectiveNoCache(r, fresh, hit, meta.FetchedAt)
	if hit && fresh && !wantRefresh {
		s.writeOPDS2BrowsePage(w, r, feed, cached, s.remainingTTLHeader(meta.FetchedAt))
		return
	}

	resolvedURL, ok := s.resolveOPDS2TargetURL(r.Context(), feed, targetURL, cached, hit, isRoot)
	if !ok {
		if hit && (isRoot || cached.CanonicalURL != "") {
			s.writeOPDS2BrowsePage(w, r, feed, cached, "private, no-store")
			return
		}
		s.logger.WarnThrottled("nav_token_expired", feed.ID, "OPDS 2.0 navigation token expired or missing", obs.DefaultCooldown,
			"feed_id", feed.ID,
			"page_key", pageKey,
		)
		writeJSONError(w, r, http.StatusGone, "browse_token_expired", "Navigation link expired. Return to feed root.")
		return
	}

	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":"+pageKey, resolvedURL, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshOPDS2BrowsePage(sfCtx, r.Context(), feed, pageKey, resolvedURL, meta, hit, wantRefresh, isRoot)
	})
	if fail != nil {
		if hit {
			s.writeOPDS2BrowsePage(w, r, feed, cached, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	s.writeOPDS2BrowsePage(w, r, feed, page, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) resolveOPDS2TargetURL(ctx context.Context, feed config.FeedConfig, targetURL string, cached feeds.ParsedPage, hit, isRoot bool) (string, bool) {
	candidate := targetURL
	if candidate == "" && hit {
		candidate = cached.CanonicalURL
	}
	if candidate == "" {
		return "", false
	}
	if _, err := upstream.ValidateAllowedHTTPSURL(candidate, feed.AllowedHostSet); err != nil {
		s.logBlockError(ctx, feed.ID, upstream.StageCacheRecheck, err, candidate)
		return "", false
	}
	if !isRoot && targetURL == "" && cached.CanonicalURL == "" {
		return "", false
	}
	return candidate, true
}

func (s *Server) serveOPDS2InlineGroup(w http.ResponseWriter, r *http.Request, feedID, parentPageKey, groupIdxStr, cursor string) {
	if cursor != "" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for inline groups.")
		return
	}
	feed, exists := s.feedsByID[feedID]
	if !exists || feed.Format != config.FormatOPDS2 {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}
	groupIdx, err := strconv.Atoi(groupIdxStr)
	if err != nil || groupIdx < 0 {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid inline group index.")
		return
	}

	page, fetchedAt, fail := s.loadOPDS2ParentForInlineGroup(r, feed, parentPageKey)
	if fail != nil {
		writeFailureError(w, r, fail)
		return
	}
	if groupIdx >= len(page.InlineGroups) {
		s.logger.WarnThrottled("nav_token_expired", feed.ID, "OPDS 2.0 inline group index missing", obs.DefaultCooldown,
			"feed_id", feed.ID,
			"page_key", parentPageKey,
		)
		writeJSONError(w, r, http.StatusGone, "browse_token_expired", "Navigation group expired. Return to feed root.")
		return
	}

	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:  convertFeedBrowseNodes(page.InlineGroups[groupIdx]),
		Search: s.feedSearchCapabilities(feed),
	}, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) loadOPDS2ParentForInlineGroup(r *http.Request, feed config.FeedConfig, parentPageKey string) (feeds.ParsedPage, time.Time, *httpFailure) {
	cached, meta, _, hit := s.cache.GetBrowse(feed.ID, parentPageKey, s.cfg.FeedFreshTTL)
	if hit {
		if parentPageKey == "root" {
			s.recordRootDescriptor(feed.ID, cached.Search)
		}
		s.rehydrateOPDS2PageTokens(feed.ID, parentPageKey, cached)
		return cached, meta.FetchedAt, nil
	}
	if parentPageKey != "root" {
		s.logger.WarnThrottled("nav_token_expired", feed.ID, "Parent page for inline group expired", obs.DefaultCooldown,
			"feed_id", feed.ID,
			"page_key", parentPageKey,
		)
		return feeds.ParsedPage{}, time.Time{}, &httpFailure{
			status:  http.StatusGone,
			code:    "browse_token_expired",
			message: "Navigation group expired. Return to feed root.",
		}
	}
	return s.fetchOrFallbackBrowsePage(r, "browse:"+feed.ID+":root", feed.FeedURL, false, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshOPDS2BrowsePage(sfCtx, r.Context(), feed, "root", feed.FeedURL, meta, false, false, true)
	})
}

func (s *Server) runWithFeedGate(
	sfCtx, reqCtx context.Context,
	targetURL string,
	route string,
	fn func() (recovered bool, err error),
) error {
	return s.runWithUpstreamGate(
		sfCtx, targetURL,
		s.feedSem, s.feedGlobalLimiter,
		"feed_global", "feed_concurrency", route, "Feed upstream rate limit exceeded.",
		fn,
	)
}

func (s *Server) runWithUpstreamGate(
	sfCtx context.Context,
	targetURL string,
	sem *limiter.Semaphore,
	gl *limiter.GlobalLimiter,
	globalLimiterName string,
	semLimiterName string,
	route string,
	rateMsg string,
	fn func() (recovered bool, err error),
) error {
	state, retrySec, trigStatus, finishProbe := s.cooldown.Check(hostFromURL(targetURL))
	if state == cooldownActive || state == cooldownProbeWait {
		return cooldownFailure(trigStatus, retrySec)
	}
	if err := acquireUpstreamSlotAndQuotaWithObs(sfCtx, s.logger, sem, gl, globalLimiterName, semLimiterName, route, rateMsg); err != nil {
		if state == cooldownProbe && finishProbe != nil {
			finishProbe(false)
		}
		return err
	}
	defer sem.Release()

	recovered, err := fn()
	if state == cooldownProbe && finishProbe != nil {
		finishProbe(recovered)
	}
	return err
}

func (s *Server) refreshOPDS2BrowsePage(
	sfCtx, reqCtx context.Context,
	feed config.FeedConfig,
	pageKey string,
	targetURL string,
	prevMeta cache.FeedMeta,
	hasCached bool,
	wantRefresh bool,
	isRoot bool,
) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if page, meta, ok := s.checkFreshBrowseCache(feed.ID, pageKey, isRoot); ok {
			return page, meta, nil
		}
	}
	cond := conditionalHeadersFor(upstream.AcceptOPDS2, prevMeta, hasCached)
	var res upstream.FeedFetchResult
	route := routeLabel(reqCtx, "/v1/browse")
	err := s.runWithFeedGate(sfCtx, reqCtx, targetURL, route, func() (bool, error) {
		var fetchErr error
		res, fetchErr = s.upstream.FetchFeed(sfCtx, targetURL, feed.AllowedHostSet, cond)
		if fetchErr != nil {
			return false, s.mapUpstreamErrorWithObs(reqCtx, targetURL, route, fetchErr)
		}
		return true, nil
	})
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	return s.persistOPDS2BrowseResponse(reqCtx, feed, pageKey, targetURL, hasCached, isRoot, res)
}

func (s *Server) checkFreshBrowseCache(feedID, pageKey string, isRoot bool) (feeds.ParsedPage, cache.FeedMeta, bool) {
	again, againMeta, againFresh, againHit := s.cache.GetBrowse(feedID, pageKey, s.cfg.FeedFreshTTL)
	if !againHit || !againFresh {
		return feeds.ParsedPage{}, cache.FeedMeta{}, false
	}
	if isRoot {
		s.recordRootDescriptor(feedID, again.Search)
	}
	s.rehydrateOPDS2PageTokens(feedID, pageKey, again)
	return again, againMeta, true
}

func (s *Server) persistOPDS2BrowseResponse(
	reqCtx context.Context,
	feed config.FeedConfig,
	pageKey string,
	targetURL string,
	hasCached bool,
	isRoot bool,
	res upstream.FeedFetchResult,
) (feeds.ParsedPage, cache.FeedMeta, error) {
	if res.NotModified && hasCached {
		if page, meta, ok := s.touchCachedFeed304(feed.ID, pageKey, res.ETag, res.LastModified); ok {
			if isRoot {
				s.recordRootDescriptor(feed.ID, page.Search)
			}
			s.rehydrateOPDS2PageTokens(feed.ID, pageKey, page)
			return page, meta, nil
		}
	}
	finalURL := res.FinalURL
	if finalURL == "" {
		finalURL = targetURL
	}
	parsed, dropped, err := feeds.ParseOPDS2Page(feed.ID, finalURL, pageKey, res.Body, feed.AllowedHostSet)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream feed returned invalid OPDS 2.0 JSON."}
	}
	s.logDroppedHosts(reqCtx, feed.ID, dropped)
	if err := s.cache.UpsertFeedItems(feed.ID, parsed.Items); err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to persist feed item index."}
	}
	meta, err := s.cache.PutBrowse(feed.ID, pageKey, parsed, res.ETag, res.LastModified)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to persist feed cache."}
	}
	if isRoot {
		s.recordRootDescriptor(feed.ID, parsed.Search)
	}
	s.rehydrateOPDS2PageTokens(feed.ID, pageKey, parsed)
	return parsed, meta, nil
}

func conditionalHeadersFor(accept upstream.AcceptMode, prevMeta cache.FeedMeta, hasCached bool) upstream.ConditionalHeaders {
	cond := upstream.ConditionalHeaders{Accept: accept}
	if hasCached {
		cond.ETag = prevMeta.ETag
		cond.LastModified = prevMeta.LastModified
	}
	return cond
}

func (s *Server) refreshFeedPage(
	sfCtx, reqCtx context.Context,
	feed config.FeedConfig,
	pageKey string,
	targetURL string,
	prevMeta cache.FeedMeta,
	hasCached bool,
	wantRefresh bool,
	accept upstream.AcceptMode,
	parseFn func([]byte, string) (feeds.ParsedPage, error),
) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againMeta, againFresh, againHit := s.cache.GetBrowse(feed.ID, pageKey, s.cfg.FeedFreshTTL); againHit && againFresh {
			return again, againMeta, nil
		}
	}
	cond := conditionalHeadersFor(accept, prevMeta, hasCached)
	var res upstream.FeedFetchResult
	route := routeLabel(reqCtx, "/v1/browse")
	err := s.runWithFeedGate(sfCtx, reqCtx, targetURL, route, func() (bool, error) {
		var fetchErr error
		res, fetchErr = s.upstream.FetchFeed(sfCtx, targetURL, feed.AllowedHostSet, cond)
		if fetchErr != nil {
			return false, s.mapUpstreamErrorWithObs(reqCtx, targetURL, route, fetchErr)
		}
		return true, nil
	})
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	if res.NotModified && hasCached {
		if page, meta, ok := s.touchCachedFeed304(feed.ID, pageKey, res.ETag, res.LastModified); ok {
			return page, meta, nil
		}
	}
	parsed, err := parseFn(res.Body, res.FinalURL)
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

	pq, ok := parseSearchQuery(r.URL.RawQuery)
	if !ok {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid search query parameters.")
		return
	}
	if !s.cfg.EnableFeeds {
		s.handleLocalOnlySearch(w, r, pq)
		return
	}
	if pq.Scope != "" {
		s.handleExplicitScopedSearch(w, r, pq)
		return
	}
	s.handleUnscopedSearch(w, r, pq)
}

func (s *Server) handleLocalOnlySearch(w http.ResponseWriter, r *http.Request, pq parsedSearchQuery) {
	if pq.Scope != "" || len(pq.Fields) > 0 || pq.Cursor != "" || pq.Q == "" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Scoped parameters and pagination cursors are not supported for this search view.")
		return
	}
	localMatches := s.collectLocalAndCachedSearchMatches(pq.Q)
	s.writeBrowseResponse(w, r, localMatches, "", "private, max-age=300")
}

func (s *Server) handleExplicitScopedSearch(w http.ResponseWriter, r *http.Request, pq parsedSearchQuery) {
	if pq.Scope == "gutenberg" {
		if !s.cfg.HasGutenbergSearch || len(pq.Fields) > 0 || pq.Q == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid search scope or parameters.")
			return
		}
		s.handleGutenbergSearch(w, r, pq.Q, pq.Cursor, false)
		return
	}
	feed, exists := s.feedsByID[pq.Scope]
	if !exists {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Unknown search scope.")
		return
	}
	if feed.Format == config.FormatGutenbergOPDS {
		if len(pq.Fields) > 0 || pq.Q == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Structured filter fields are not supported for Gutenberg search.")
			return
		}
		s.handleGutenbergSearch(w, r, pq.Q, pq.Cursor, false)
		return
	}
	if feed.Format != config.FormatOPDS2 {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Selected feed does not support remote search.")
		return
	}
	s.handleOPDS2ScopedSearch(w, r, feed, pq, false)
}

func (s *Server) handleUnscopedSearch(w http.ResponseWriter, r *http.Request, pq parsedSearchQuery) {
	if s.cfg.HasGutenbergSearch {
		if len(pq.Fields) > 0 || pq.Q == "" {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid search parameters for Gutenberg search.")
			return
		}
		s.handleGutenbergSearch(w, r, pq.Q, pq.Cursor, true)
		return
	}
	targetFeed, hasRemote := s.selectFirstOPDS2SearchTarget()
	if !hasRemote {
		s.handleLocalOnlySearch(w, r, pq)
		return
	}
	s.handleOPDS2ScopedSearch(w, r, targetFeed, pq, len(pq.Fields) == 0)
}

func (s *Server) selectFirstOPDS2SearchTarget() (config.FeedConfig, bool) {
	var firstUnloaded *config.FeedConfig
	for i := range s.cfg.Feeds {
		f := s.cfg.Feeds[i]
		if f.Format != config.FormatOPDS2 {
			continue
		}
		entry := s.getOrLoadRootDesc(f.ID)
		if entry.state == rootDescSearchable {
			return f, true
		}
		if entry.state == rootDescUnloaded && firstUnloaded == nil {
			firstUnloaded = &s.cfg.Feeds[i]
		}
	}
	if firstUnloaded != nil {
		return *firstUnloaded, true
	}
	return config.FeedConfig{}, false
}

func (s *Server) handleOPDS2ScopedSearch(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, pq parsedSearchQuery, mergeLocal bool) {
	entry := s.getOrLoadRootDesc(feed.ID)
	if entry.state == rootDescUnloaded {
		s.triggerBackgroundRootWarm(feed)
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, r, http.StatusServiceUnavailable, "upstream_unavailable", "Feed search capabilities are warming up. Retry shortly.")
		return
	}
	if entry.state != rootDescSearchable || entry.desc == nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Selected feed does not advertise search.")
		return
	}
	if !validateOPDS2SearchFields(entry.desc, pq.Fields) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Unsupported or colliding search field parameter.")
		return
	}

	targetURL, cursorKey, fail := s.resolveOPDS2SearchURL(r.Context(), feed, entry.desc, pq)
	if fail != nil {
		writeFailureError(w, r, fail)
		return
	}
	cacheKey := cache.ScopedSearchCacheKey(feed.ID, pq.Q, pq.Fields, cursorKey)
	cachedEntry, fresh, hit := s.searchCache.GetPage(cacheKey, s.cfg.FeedFreshTTL)
	wantRefresh := s.effectiveNoCache(r, fresh, hit, cachedEntry.FetchedAt)
	if hit && fresh && !wantRefresh {
		s.rehydrateOPDS2PageTokens(feed.ID, "", cachedEntry.Page)
		s.writeOPDS2SearchResponse(w, r, feed, cachedEntry.Page, pq.Q, cursorKey, mergeLocal, s.remainingTTLHeader(cachedEntry.FetchedAt))
		return
	}

	page, fetchedAt, fetchFail := s.fetchOrFallbackBrowsePage(r, "search:"+cacheKey, targetURL, wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshOPDS2SearchPage(sfCtx, r.Context(), feed, targetURL, cacheKey, wantRefresh)
	})
	if fetchFail != nil {
		if hit {
			s.rehydrateOPDS2PageTokens(feed.ID, "", cachedEntry.Page)
			s.writeOPDS2SearchResponse(w, r, feed, cachedEntry.Page, pq.Q, cursorKey, mergeLocal, "private, no-store")
			return
		}
		writeFailureError(w, r, fetchFail)
		return
	}
	s.writeOPDS2SearchResponse(w, r, feed, page, pq.Q, cursorKey, mergeLocal, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) resolveOPDS2SearchURL(ctx context.Context, feed config.FeedConfig, desc *feeds.SearchDescriptor, pq parsedSearchQuery) (string, string, *httpFailure) {
	if pq.Cursor != "" {
		cFeed, cHash, ok := cache.ParseNavToken(pq.Cursor)
		if !ok || cFeed != feed.ID {
			return "", "", &httpFailure{status: http.StatusBadRequest, code: "invalid_request", message: "Invalid pagination cursor."}
		}
		tokEntry, exists := s.navTokens.Get(feed.ID, cHash)
		if !exists {
			s.logger.WarnThrottled("nav_token_expired", feed.ID, "OPDS 2.0 search cursor expired", obs.DefaultCooldown,
				"feed_id", feed.ID,
			)
			return "", "", &httpFailure{status: http.StatusGone, code: "browse_token_expired", message: "Search cursor expired. Submit search again."}
		}
		if _, err := upstream.ValidateAllowedHTTPSURL(tokEntry.UpstreamURL, feed.AllowedHostSet); err != nil {
			s.logBlockError(ctx, feed.ID, upstream.StageCacheRecheck, err, tokEntry.UpstreamURL)
			return "", "", &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Search cursor violates feed allowlist."}
		}
		return tokEntry.UpstreamURL, pq.Cursor, nil
	}
	tmpl, err := opds2.ParseSearchTemplate(desc.RawHref, desc.FinalURL)
	if err != nil {
		return "", "", &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Invalid feed search template."}
	}
	expanded, err := tmpl.Expand(pq.Q, pq.Fields)
	if err != nil {
		return "", "", &httpFailure{status: http.StatusBadRequest, code: "invalid_request", message: "Invalid search query fields."}
	}
	if _, err := upstream.ValidateAllowedHTTPSURL(expanded, feed.AllowedHostSet); err != nil {
		s.logBlockError(ctx, feed.ID, upstream.StageTemplateExpand, err, expanded)
		return "", "", &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Expanded search URL violates feed allowlist."}
	}
	return expanded, "", nil
}

func (s *Server) refreshOPDS2SearchPage(
	sfCtx, reqCtx context.Context,
	feed config.FeedConfig,
	targetURL string,
	cacheKey string,
	wantRefresh bool,
) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againFresh, againHit := s.searchCache.GetPage(cacheKey, s.cfg.FeedFreshTTL); againHit && againFresh {
			s.rehydrateOPDS2PageTokens(feed.ID, "", again.Page)
			return again.Page, cache.FeedMeta{FetchedAt: again.FetchedAt}, nil
		}
	}
	var res upstream.FeedFetchResult
	route := routeLabel(reqCtx, "/v1/search")
	err := s.runWithFeedGate(sfCtx, reqCtx, targetURL, route, func() (bool, error) {
		var fetchErr error
		res, fetchErr = s.upstream.FetchFeed(sfCtx, targetURL, feed.AllowedHostSet, upstream.ConditionalHeaders{Accept: upstream.AcceptOPDS2})
		if fetchErr != nil {
			return false, s.mapUpstreamErrorWithObs(reqCtx, targetURL, route, fetchErr)
		}
		return true, nil
	})
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	finalURL := res.FinalURL
	if finalURL == "" {
		finalURL = targetURL
	}
	parsed, dropped, err := feeds.ParseOPDS2Page(feed.ID, finalURL, "", res.Body, feed.AllowedHostSet)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream search returned invalid OPDS 2.0 JSON."}
	}
	s.logDroppedHosts(reqCtx, feed.ID, dropped)
	if err := s.cache.UpsertFeedItems(feed.ID, parsed.Items); err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to persist search item index."}
	}
	stored := s.searchCache.PutPage(cacheKey, parsed)
	s.rehydrateOPDS2PageTokens(feed.ID, "", stored.Page)
	return stored.Page, cache.FeedMeta{FetchedAt: stored.FetchedAt}, nil
}

func (s *Server) handleGutenbergSearch(w http.ResponseWriter, r *http.Request, query, cursor string, mergeLocal bool) {
	start, err := feeds.ParseGutenbergCursor(cursor)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid pagination cursor.")
		return
	}
	canonicalCursor := ""
	if start > 1 {
		canonicalCursor = "p" + strconv.Itoa(start)
	}
	cacheKey := cache.ScopedSearchCacheKey("gutenberg", query, nil, canonicalCursor)
	entry, fresh, hit := s.searchCache.GetPage(cacheKey, s.cfg.FeedFreshTTL)
	wantRefresh := s.effectiveNoCache(r, fresh, hit, entry.FetchedAt)
	searchCaps := &BrowseSearchCapabilities{
		Supported:   true,
		ActiveScope: "gutenberg",
		Scopes:      []BrowseSearchScope{{ID: "gutenberg", Label: "Project Gutenberg"}},
	}

	if hit && fresh && !wantRefresh {
		nodes := s.maybeMergeLocalSearch(query, start, entry.Page.Items, mergeLocal)
		s.writeFullBrowseResponse(w, r, BrowseResponse{Nodes: nodes, NextCursor: entry.Page.NextCursor, Search: searchCaps}, s.remainingTTLHeader(entry.FetchedAt))
		return
	}

	page, fetchedAt, fail := s.fetchOrFallbackBrowsePage(r, "search:"+cacheKey, "https://www.gutenberg.org/", wantRefresh, func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error) {
		return s.refreshGutenbergSearchPage(sfCtx, r.Context(), query, start, cacheKey, wantRefresh)
	})
	if fail != nil {
		if hit {
			nodes := s.maybeMergeLocalSearch(query, start, entry.Page.Items, mergeLocal)
			s.writeFullBrowseResponse(w, r, BrowseResponse{Nodes: nodes, NextCursor: entry.Page.NextCursor, Search: searchCaps}, "private, no-store")
			return
		}
		writeFailureError(w, r, fail)
		return
	}
	nodes := s.maybeMergeLocalSearch(query, start, page.Items, mergeLocal)
	s.writeFullBrowseResponse(w, r, BrowseResponse{Nodes: nodes, NextCursor: page.NextCursor, Search: searchCaps}, s.remainingTTLHeader(fetchedAt))
}

func (s *Server) maybeMergeLocalSearch(query string, start int, remoteItems []feeds.FeedItem, mergeLocal bool) []BrowseNode {
	if !mergeLocal {
		return convertFeedBrowseNodes(feeds.BuildGutenbergBrowseNodes(remoteItems))
	}
	return s.mergeSearchPageNodes(query, start, remoteItems)
}

func (s *Server) refreshGutenbergSearchPage(sfCtx, reqCtx context.Context, query string, start int, cacheKey string, wantRefresh bool) (feeds.ParsedPage, cache.FeedMeta, error) {
	if !wantRefresh {
		if again, againFresh, againHit := s.searchCache.GetPage(cacheKey, s.cfg.FeedFreshTTL); againHit && againFresh {
			return again.Page, cache.FeedMeta{FetchedAt: again.FetchedAt}, nil
		}
	}
	searchURL := feeds.BuildGutenbergSearchURL(query, start)
	state, retrySec, trigStatus, finishProbe := s.cooldown.Check("www.gutenberg.org")
	if state == cooldownActive || state == cooldownProbeWait {
		return feeds.ParsedPage{}, cache.FeedMeta{}, cooldownFailure(trigStatus, retrySec)
	}

	route := routeLabel(reqCtx, "/v1/search")
	if err := acquireUpstreamSlotAndQuotaWithObs(sfCtx, s.logger, s.feedSem, s.feedGlobalLimiter, "feed_global", "feed_concurrency", route, "Feed upstream rate limit exceeded."); err != nil {
		if state == cooldownProbe && finishProbe != nil {
			finishProbe(false)
		}
		return feeds.ParsedPage{}, cache.FeedMeta{}, err
	}
	defer s.feedSem.Release()

	gutenbergAllowed := map[string]struct{}{"www.gutenberg.org": {}}
	res, err := s.upstream.FetchFeed(sfCtx, searchURL, gutenbergAllowed, upstream.ConditionalHeaders{})
	if state == cooldownProbe && finishProbe != nil {
		finishProbe(err == nil)
	}
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, s.mapUpstreamErrorWithObs(reqCtx, searchURL, route, err)
	}
	parsed, err := feeds.ParseGutenbergOPDS(res.Body, start)
	if err != nil {
		return feeds.ParsedPage{}, cache.FeedMeta{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream search returned invalid XML."}
	}
	stored := s.searchCache.PutPage(cacheKey, parsed)
	return stored.Page, cache.FeedMeta{FetchedAt: stored.FetchedAt}, nil
}

type sfPageResult struct {
	page      feeds.ParsedPage
	fetchedAt time.Time
}

func (s *Server) fetchOrFallbackBrowsePage(
	r *http.Request,
	sfKey string,
	targetURL string,
	wantRefresh bool,
	workFn func(sfCtx context.Context) (feeds.ParsedPage, cache.FeedMeta, error),
) (feeds.ParsedPage, time.Time, *httpFailure) {
	if state, remSec, trigStatus := s.cooldown.Peek(hostFromURL(targetURL)); state == cooldownActive || state == cooldownProbeWait {
		return feeds.ParsedPage{}, time.Time{}, cooldownFailure(trigStatus, remSec)
	}
	if fail := s.checkCallerAndGlobalPeek(r, s.feedGlobalLimiter, "feed_global", routeLabel(r.Context(), "/v1/browse")); fail != nil {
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
		return extractSFPageResult(res.Val, res.Err)
	case <-r.Context().Done():
		return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusGatewayTimeout, code: "upstream_timeout", message: "Request canceled."}
	}
}

func extractSFPageResult(val any, err error) (feeds.ParsedPage, time.Time, *httpFailure) {
	if err != nil {
		var f *httpFailure
		if errors.As(err, &f) {
			return feeds.ParsedPage{}, time.Time{}, f
		}
		return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream feed request failed."}
	}
	okRes, ok := val.(sfPageResult)
	if !ok {
		return feeds.ParsedPage{}, time.Time{}, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Unexpected internal feed result."}
	}
	return okRes.page, okRes.fetchedAt, nil
}

func (s *Server) triggerBackgroundRootWarm(feed config.FeedConfig) {
	if s.upstream == nil || s.feedSem == nil {
		return
	}
	s.feedFlight.DoChan("browse:"+feed.ID+":root", func() (any, error) {
		ctx, cancel := context.WithTimeout(s.bgCtx, s.cfg.FeedUpstreamTimeout)
		defer cancel()
		var meta cache.FeedMeta
		var hit bool
		if s.cache != nil {
			_, meta, _, hit = s.cache.GetBrowse(feed.ID, "root", s.cfg.FeedFreshTTL)
		}
		res, err := s.fetchOPDS2RootForWarm(ctx, feed, meta, hit)
		if err == nil {
			s.recordRootDescriptor(feed.ID, res.page.Search)
			s.rehydrateNavTokens(feed.ID, res.page.NavLinks)
		}
		return res, err
	})
}

func acquireUpstreamSlotAndQuotaWithObs(
	sfCtx context.Context,
	logger *obs.Logger,
	sem *limiter.Semaphore,
	gl *limiter.GlobalLimiter,
	globalLimiterName string,
	semLimiterName string,
	route string,
	rateMsg string,
) error {
	if err := sem.Acquire(sfCtx); err != nil {
		if upstream.IsTimeout(err) && logger != nil {
			logger.WarnThrottled("upstream_concurrency_timeout", semLimiterName, "Upstream concurrency wait timed out", obs.DefaultCooldown,
				"limiter", semLimiterName,
				"route", route,
			)
		}
		return mapUpstreamError(err)
	}
	if gl != nil {
		if ok, retry, reason := gl.AllowWithReason(); !ok {
			sem.Release()
			if logger != nil {
				logger.WarnThrottled("upstream_rate_limited", globalLimiterName, rateMsg, obs.DefaultCooldown,
					"limiter", globalLimiterName,
					"limit_kind", reason,
					"retry_after_sec", retry,
					"route", route,
				)
			}
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: rateMsg, retryAfter: retry}
		}
	}
	return nil
}

func (s *Server) checkCallerAndGlobalPeek(r *http.Request, globalLim *limiter.GlobalLimiter, globalLimiterName, route string) *httpFailure {
	if fail := s.allowCallerLimiter(r, route); fail != nil {
		return fail
	}
	if globalLim != nil {
		if ok, retry, reason := globalLim.PeekWithReason(); !ok {
			s.logger.WarnThrottled("upstream_rate_limited", globalLimiterName, "Upstream rate limit exceeded.", obs.DefaultCooldown,
				"limiter", globalLimiterName,
				"limit_kind", reason,
				"retry_after_sec", retry,
				"route", route,
			)
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "Upstream rate limit exceeded.", retryAfter: retry}
		}
	}
	return nil
}

func (s *Server) allowCallerLimiter(r *http.Request, route string) *httpFailure {
	userID := strings.TrimSpace(r.Header.Get("X-LongMorse-User-Id"))
	isAnon := userID == "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-LongMorse-Role")), "anonymous")
	if isAnon {
		if s.anonLimiter == nil {
			return nil
		}
		if ok, retry, reason := s.anonLimiter.AllowWithReason(); !ok {
			s.logger.WarnThrottled("upstream_rate_limited", "anon", "Anonymous upstream rate limit exceeded.", obs.DefaultCooldown,
				"limiter", "anon",
				"limit_kind", reason,
				"retry_after_sec", retry,
				"route", route,
			)
			return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "Anonymous upstream rate limit exceeded.", retryAfter: retry}
		}
		return nil
	}
	if s.userLimiter == nil {
		return nil
	}
	if ok, retry := s.userLimiter.Allow(userID); !ok {
		s.logger.WarnThrottled("upstream_rate_limited", "user", "User upstream rate limit exceeded.", obs.DefaultCooldown,
			"limiter", "user",
			"limit_kind", "token_bucket",
			"retry_after_sec", retry,
			"route", route,
		)
		return &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "User upstream rate limit exceeded.", retryAfter: retry}
	}
	return nil
}

func (s *Server) recordRootDescriptor(feedID string, desc *feeds.SearchDescriptor) {
	s.rootDescsMu.Lock()
	defer s.rootDescsMu.Unlock()
	if desc == nil {
		s.rootDescs[feedID] = rootDescEntry{state: rootDescSearchless}
		return
	}
	s.rootDescs[feedID] = rootDescEntry{state: rootDescSearchable, desc: desc}
}

func (s *Server) getOrLoadRootDesc(feedID string) rootDescEntry {
	s.rootDescsMu.RLock()
	entry, ok := s.rootDescs[feedID]
	s.rootDescsMu.RUnlock()
	if ok && entry.state != rootDescUnloaded {
		return entry
	}
	if s.cache == nil {
		return rootDescEntry{state: rootDescUnloaded}
	}
	cached, _, _, hit := s.cache.GetBrowse(feedID, "root", s.cfg.FeedFreshTTL)
	if !hit {
		return rootDescEntry{state: rootDescUnloaded}
	}
	s.recordRootDescriptor(feedID, cached.Search)
	s.rehydrateNavTokens(feedID, cached.NavLinks)
	if cached.Search == nil {
		return rootDescEntry{state: rootDescSearchless}
	}
	return rootDescEntry{state: rootDescSearchable, desc: cached.Search}
}

func (s *Server) feedSearchCapabilities(feed config.FeedConfig) *BrowseSearchCapabilities {
	entry := s.getOrLoadRootDesc(feed.ID)
	if entry.state != rootDescSearchable || entry.desc == nil {
		return nil
	}
	return &BrowseSearchCapabilities{
		Supported:   true,
		ActiveScope: feed.ID,
		Scopes: []BrowseSearchScope{{
			ID:     feed.ID,
			Label:  truncateUTF8Runes(feed.Title, 128),
			Fields: convertSearchFields(entry.desc.Fields),
		}},
	}
}

func (s *Server) rehydrateOPDS2PageTokens(feedID, pageKey string, page feeds.ParsedPage) {
	s.rehydrateNavTokens(feedID, page.NavLinks)
	if strings.HasPrefix(pageKey, "n_") && page.CanonicalURL != "" {
		hash22 := strings.TrimPrefix(pageKey, "n_")
		evicted := s.navTokens.Put(hash22, cache.NavTokenEntry{
			FeedID:      feedID,
			Kind:        cache.NavTokenPage,
			UpstreamURL: page.CanonicalURL,
			CreatedAt:   s.now().UTC(),
		}, s.now().UTC(), s.cfg.FeedFreshTTL)
		if evicted > 0 {
			s.logger.WarnThrottled("nav_token_early_eviction", feedID, "Fresh OPDS 2.0 navigation tokens evicted early", obs.DefaultCooldown,
				"feed_id", feedID,
				"evicted_count", evicted,
			)
		}
	}
}

func (s *Server) rehydrateNavTokens(feedID string, navLinks []feeds.NavLink) {
	if len(navLinks) == 0 {
		return
	}
	evicted := s.navTokens.PutBatch(feedID, navLinks, s.now().UTC(), s.cfg.FeedFreshTTL)
	if evicted > 0 {
		s.logger.WarnThrottled("nav_token_early_eviction", feedID, "Fresh OPDS 2.0 navigation tokens evicted early", obs.DefaultCooldown,
			"feed_id", feedID,
			"evicted_count", evicted,
		)
	}
}

func (s *Server) logDroppedHosts(ctx context.Context, feedID string, dropped map[string]int) {
	reqID := obs.RequestIDFromContext(ctx)
	for host, count := range dropped {
		s.logger.Alert("ssrf_blocked", host, "Dropped disallowed OPDS 2.0 host link", obs.DefaultCooldown,
			"stage", string(upstream.StageLinkParse),
			"block_reason", string(upstream.ReasonHostNotAllowed),
			"target_host", host,
			"feed_id", feedID,
			"dropped_count", count,
			"request_id", reqID,
		)
	}
}

func (s *Server) logBlockError(ctx context.Context, feedID string, fallbackStage upstream.BlockStage, err error, rawURL string) {
	var be *upstream.BlockError
	if errors.As(err, &be) {
		s.logger.Alert("ssrf_blocked", be.TargetHost, "Blocked disallowed upstream URL", obs.DefaultCooldown,
			"stage", string(be.Stage),
			"block_reason", string(be.Reason),
			"target_host", be.TargetHost,
			"blocked_ip_class", be.BlockedIPClass,
			"feed_id", feedID,
			"request_id", obs.RequestIDFromContext(ctx),
		)
		return
	}
	host := hostFromURL(rawURL)
	s.logger.Alert("ssrf_blocked", host, "Blocked disallowed upstream URL", obs.DefaultCooldown,
		"stage", string(fallbackStage),
		"block_reason", string(upstream.ReasonHostNotAllowed),
		"target_host", host,
		"feed_id", feedID,
		"request_id", obs.RequestIDFromContext(ctx),
	)
}

func (s *Server) mapUpstreamErrorWithObs(ctx context.Context, targetURL, route string, err error) *httpFailure {
	var be *upstream.BlockError
	if errors.As(err, &be) {
		s.logger.Alert("ssrf_blocked", be.TargetHost, "Upstream request blocked by security policy", obs.DefaultCooldown,
			"stage", string(be.Stage),
			"block_reason", string(be.Reason),
			"target_host", be.TargetHost,
			"blocked_ip_class", be.BlockedIPClass,
			"request_id", obs.RequestIDFromContext(ctx),
			"route", route,
		)
		return mapUpstreamError(err)
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) && (ue.StatusCode == http.StatusTooManyRequests || ue.StatusCode == http.StatusServiceUnavailable) {
		reqHost := hostFromURL(targetURL)
		finalHost := hostFromURL(ue.FinalURL)
		dur := s.cooldown.Record([]string{reqHost, finalHost}, ue.StatusCode, ue.RetryAfter)
		s.logger.WarnThrottled("upstream_throttled", reqHost, "Upstream host returned throttling response", obs.DefaultCooldown,
			"host", reqHost,
			"status_code", ue.StatusCode,
			"cooldown_sec", int(dur.Seconds()),
			"route", route,
		)
		return cooldownFailure(ue.StatusCode, int(dur.Seconds()))
	}
	return mapUpstreamError(err)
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
	remoteNodes := convertFeedBrowseNodes(feeds.BuildGutenbergBrowseNodes(remoteItems))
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
		EditionDetail:    item.EditionDetail,
		ContentType:      "application/epub+zip",
		ByteSizeEstimate: item.ByteSizeEstimate,
		LibraryEntry:     &libTrue,
		Acquisition:      "download",
	}
}

func (s *Server) writeOPDS2BrowsePage(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, page feeds.ParsedPage, cacheControl string) {
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:      convertFeedBrowseNodes(page.Nodes),
		NextCursor: page.NextCursor,
		Search:     s.feedSearchCapabilities(feed),
		Facets:     convertFacets(page.Facets),
	}, cacheControl)
}

func (s *Server) writeOPDS2SearchResponse(w http.ResponseWriter, r *http.Request, feed config.FeedConfig, page feeds.ParsedPage, query, cursor string, mergeLocal bool, cacheControl string) {
	nodes := convertFeedBrowseNodes(page.Nodes)
	if mergeLocal && cursor == "" && query != "" {
		localNodes := s.collectLocalAndCachedSearchMatches(query)
		nodes = deduplicateBrowseNodes(localNodes, nodes)
	}
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:      nodes,
		NextCursor: page.NextCursor,
		Search:     s.feedSearchCapabilities(feed),
		Facets:     convertFacets(page.Facets),
	}, cacheControl)
}

func deduplicateBrowseNodes(first, second []BrowseNode) []BrowseNode {
	out := make([]BrowseNode, 0, len(first)+len(second))
	seen := make(map[string]struct{}, len(first)+len(second))
	for _, n := range first {
		seen[n.ID] = struct{}{}
		out = append(out, n)
	}
	for _, n := range second {
		if _, dup := seen[n.ID]; dup {
			continue
		}
		seen[n.ID] = struct{}{}
		out = append(out, n)
	}
	return out
}

func convertFeedBrowseNodes(in []feeds.BrowseNode) []BrowseNode {
	out := make([]BrowseNode, 0, len(in))
	for _, n := range in {
		out = append(out, BrowseNode{
			ID:               n.ID,
			Kind:             n.Kind,
			Title:            n.Title,
			Subtitle:         n.Subtitle,
			WorkID:           n.WorkID,
			WorkTitle:        n.WorkTitle,
			Language:         n.Language,
			EditionDetail:    n.EditionDetail,
			ContentType:      n.ContentType,
			ByteSizeEstimate: n.ByteSizeEstimate,
			LibraryEntry:     n.LibraryEntry,
			Acquisition:      n.Acquisition,
		})
	}
	return out
}

func convertSearchFields(in []feeds.SearchField) []BrowseSearchField {
	if len(in) == 0 {
		return nil
	}
	out := make([]BrowseSearchField, 0, len(in))
	for _, f := range in {
		out = append(out, BrowseSearchField{Name: f.Name, Label: f.Label})
	}
	return out
}

func convertFacets(in []feeds.FacetGroup) []BrowseFacetGroup {
	if len(in) == 0 {
		return nil
	}
	out := make([]BrowseFacetGroup, 0, len(in))
	for _, g := range in {
		opts := make([]BrowseFacetOption, 0, len(g.Options))
		for _, o := range g.Options {
			opts = append(opts, BrowseFacetOption{
				ID:     o.ID,
				Title:  o.Title,
				Count:  o.Count,
				Active: o.Active,
			})
		}
		out = append(out, BrowseFacetGroup{Title: g.Title, Options: opts})
	}
	return out
}

func (s *Server) writeBrowseResponse(w http.ResponseWriter, r *http.Request, nodes []BrowseNode, nextCursor, cacheControl string) {
	s.writeFullBrowseResponse(w, r, BrowseResponse{
		Nodes:      nodes,
		NextCursor: nextCursor,
	}, cacheControl)
}

func (s *Server) writeFullBrowseResponse(w http.ResponseWriter, r *http.Request, resp BrowseResponse, cacheControl string) {
	if resp.Nodes == nil {
		resp.Nodes = make([]BrowseNode, 0)
	}
	body, err := json.Marshal(resp)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "internal_error", "Failed to encode browse response.")
		return
	}
	w.Header().Set("Cache-Control", cacheControl)
	writeJSONBytes(w, r, http.StatusOK, body)
}

func parseSearchQuery(rawQuery string) (parsedSearchQuery, bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return parsedSearchQuery{}, false
	}
	pq := parsedSearchQuery{
		Fields: make(map[string]string),
	}
	for k, vals := range values {
		if len(vals) != 1 || !assignSearchParam(&pq, k, vals[0]) {
			return parsedSearchQuery{}, false
		}
	}
	if len(pq.Fields) == 0 {
		pq.Fields = nil
	}
	if pq.Q == "" && len(pq.Fields) == 0 {
		return parsedSearchQuery{}, false
	}
	return pq, true
}

func assignSearchParam(pq *parsedSearchQuery, k, rawVal string) bool {
	switch k {
	case "q":
		trimmed := strings.TrimSpace(rawVal)
		if !validPrintableRunes(trimmed, 0, maxSearchQueryRunes) {
			return false
		}
		pq.Q = trimmed
		return true
	case "scope":
		trimmed := strings.TrimSpace(rawVal)
		if trimmed == "" || !isValidBrowseNodeID(trimmed) {
			return false
		}
		pq.Scope = trimmed
		return true
	case "cursor":
		pq.Cursor = strings.TrimSpace(rawVal)
		return pq.Cursor != ""
	default:
		name, ok := strings.CutPrefix(k, "field_")
		if !ok || !fieldParamNameRe.MatchString(name) {
			return false
		}
		trimmed := strings.TrimSpace(rawVal)
		if trimmed == "" || !validPrintableRunes(trimmed, 1, maxSearchFieldRunes) {
			return false
		}
		if len(pq.Fields) >= maxSearchFields {
			return false
		}
		pq.Fields[name] = trimmed
		return true
	}
}

func validateOPDS2SearchFields(desc *feeds.SearchDescriptor, fields map[string]string) bool {
	if len(fields) == 0 {
		return true
	}
	allowed := make(map[string]struct{}, len(desc.Fields))
	for _, f := range desc.Fields {
		allowed[f.Name] = struct{}{}
	}
	for k := range fields {
		if k == desc.QueryParam {
			return false
		}
		if _, ok := allowed[k]; !ok {
			return false
		}
	}
	return true
}

func validPrintableRunes(s string, minRunes, maxRunes int) bool {
	if !utf8.ValidString(s) {
		return false
	}
	count := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
		count++
	}
	return count >= minRunes && count <= maxRunes
}

func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return strings.TrimSpace(s[:i])
		}
		count++
	}
	return s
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

func routeLabel(ctx context.Context, def string) string {
	_ = ctx
	return def
}
