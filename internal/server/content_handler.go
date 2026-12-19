package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const streamCopyChunkBytes = 64 * 1024

type contentFlightResult struct {
	committed   bool
	passthrough bool
	tmpName     string
	sizeBytes   int64
}

func (s *Server) handleContent(w http.ResponseWriter, r *http.Request, workRef string) {
	if !workRefRe.MatchString(workRef) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid content work reference.")
		return
	}
	if entry, ok := s.samplesByID[workRef]; ok {
		writeStaticEPUBBytes(w, r, entry.ArchiveBytes)
		return
	}
	if !s.cfg.EnableFeeds {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
		return
	}

	if gutenbergID, ok := strings.CutPrefix(workRef, "gutenberg/"); ok {
		if !s.cfg.HasGutenbergSearch || !gutenbergIDRe.MatchString(gutenbergID) {
			writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
			return
		}
		s.handleGutenbergContent(w, r, workRef, gutenbergID)
		return
	}

	parts := strings.Split(workRef, "/")
	if len(parts) != 2 || !genericItemKeyRe.MatchString(parts[1]) {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
		return
	}
	feed, exists := s.feedsByID[parts[0]]
	if !exists || (feed.Format != config.FormatAtomRSS && feed.Format != config.FormatOPDS2) {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
		return
	}
	s.handleGenericFeedContent(w, r, workRef, feed, parts[1])
}

func (s *Server) handleGutenbergContent(w http.ResponseWriter, r *http.Request, workRef, bookID string) {
	allowed := map[string]struct{}{"www.gutenberg.org": {}}
	if s.serveCachedEPUB(w, r, "gutenberg", bookID, allowed) {
		return
	}
	if neg, ok := s.negativeCache.Get(workRef); ok {
		writeJSONError(w, r, neg.StatusCode, neg.Code, neg.Message)
		return
	}
	if state, remSec, trigStatus := s.cooldown.Peek("www.gutenberg.org"); state == cooldownActive || state == cooldownProbeWait {
		writeFailureError(w, r, cooldownFailure(trigStatus, remSec))
		return
	}
	s.serveUpstreamEPUB(w, r, workRef, "gutenberg", bookID, allowed, func(sfCtx context.Context, dst *os.File) (upstream.EPUBFetchResult, error) {
		return s.fetchGutenbergWithFallback(sfCtx, r.Context(), workRef, bookID, dst)
	})
}

func (s *Server) handleGenericFeedContent(w http.ResponseWriter, r *http.Request, workRef string, feed config.FeedConfig, itemKey string) {
	subDir := path.Join("feeds", feed.ID)
	if s.serveCachedEPUB(w, r, subDir, itemKey, feed.AllowedHostSet) {
		return
	}
	targetURL, found := s.cache.ResolveFeedItemURL(feed.ID, itemKey)
	if !found {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
		return
	}
	if _, err := upstream.ValidateAllowedHTTPSURL(targetURL, feed.AllowedHostSet); err != nil {
		s.logBlockError(r.Context(), feed.ID, upstream.StageCacheRecheck, err, targetURL)
		writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Cached EPUB URL violates active host allowlist.")
		return
	}
	if state, remSec, trigStatus := s.cooldown.Peek(hostFromURL(targetURL)); state == cooldownActive || state == cooldownProbeWait {
		writeFailureError(w, r, cooldownFailure(trigStatus, remSec))
		return
	}
	s.serveUpstreamEPUB(w, r, workRef, subDir, itemKey, feed.AllowedHostSet, func(sfCtx context.Context, dst *os.File) (upstream.EPUBFetchResult, error) {
		var res upstream.EPUBFetchResult
		err := s.runWithUpstreamGate(
			sfCtx, targetURL,
			s.contentSem, s.contentGlobalLimiter,
			"content_global", "content_concurrency", "/v1/content", "Upstream EPUB rate limit exceeded.",
			func() (bool, error) {
				var fetchErr error
				res, fetchErr = s.upstream.FetchEPUBToFile(sfCtx, targetURL, feed.AllowedHostSet, dst)
				if fetchErr == nil {
					return true, nil
				}
				if errors.Is(fetchErr, upstream.ErrUpstreamNotFound) {
					return true, &httpFailure{status: http.StatusNotFound, code: "not_found", message: "Upstream EPUB was not found."}
				}
				return false, s.mapUpstreamErrorWithObs(r.Context(), targetURL, "/v1/content", fetchErr)
			},
		)
		return res, err
	})
}

func (s *Server) serveCachedEPUB(w http.ResponseWriter, r *http.Request, subDir, finalKey string, allowedHosts map[string]struct{}) bool {
	if s.cache == nil {
		return false
	}
	f, meta, ok := s.cache.OpenEPUB(subDir, finalKey)
	if !ok {
		return false
	}
	defer f.Close() //nolint:errcheck // closing read-only cache file after response

	if _, hostAllowed := allowedHosts[strings.ToLower(meta.SourceHost)]; !hostAllowed {
		return false
	}
	streamEPUBFile(w, r, f, meta.SizeBytes)
	return true
}

func (s *Server) serveUpstreamEPUB(
	w http.ResponseWriter,
	r *http.Request,
	workRef, subDir, finalKey string,
	allowedHosts map[string]struct{},
	fetchFn func(sfCtx context.Context, dst *os.File) (upstream.EPUBFetchResult, error),
) {
	if fail := s.checkCallerAndGlobalPeek(r, s.contentGlobalLimiter, "content_global", "/v1/content"); fail != nil {
		writeFailureError(w, r, fail)
		return
	}

	release := s.passthrough.AcquireLease(workRef)
	defer release(s.cache)

	ch := s.contentFlight.DoChan(workRef, func() (any, error) {
		return s.executeContentFetch(workRef, subDir, finalKey, allowedHosts, fetchFn)
	})

	select {
	case res := <-ch:
		s.handleContentFlightCompletion(w, r, subDir, finalKey, allowedHosts, res.Val, res.Err)
	case <-r.Context().Done():
		return
	}
}

func (s *Server) executeContentFetch(
	workRef, subDir, finalKey string,
	allowedHosts map[string]struct{},
	fetchFn func(sfCtx context.Context, dst *os.File) (upstream.EPUBFetchResult, error),
) (any, error) {
	if existing, meta, ok := s.cache.OpenEPUB(subDir, finalKey); ok {
		_ = existing.Close() //nolint:errcheck // closed after checking committed cache entry
		if _, hostOK := allowedHosts[strings.ToLower(meta.SourceHost)]; hostOK {
			return contentFlightResult{committed: true, sizeBytes: meta.SizeBytes}, nil
		}
	}

	sfCtx, cancel := context.WithTimeout(s.bgCtx, s.cfg.ContentUpstreamTimeout)
	defer cancel()

	tf, tmpName, err := s.cache.CreateTempEPUBFile(subDir)
	if err != nil {
		return nil, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to allocate EPUB temp storage."}
	}

	res, err := fetchFn(sfCtx, tf)
	if err != nil {
		_ = tf.Close()                              //nolint:errcheck // cleanup on fetch error
		_ = s.cache.RemoveTempEPUB(subDir, tmpName) //nolint:errcheck // cleanup on fetch error
		return nil, err
	}

	if maxB := s.cache.MaxBytes(); maxB > 0 && res.SizeBytes > maxB {
		s.passthrough.RegisterTemp(workRef, subDir, tmpName, tf, s.cache)
		return contentFlightResult{passthrough: true, tmpName: tmpName, sizeBytes: res.SizeBytes}, nil
	}

	if err := s.cache.CommitTempEPUB(subDir, tmpName, finalKey, tf, cache.EPUBMeta{
		WorkRef:    workRef,
		SourceHost: res.SourceHost,
		SizeBytes:  res.SizeBytes,
	}); err != nil {
		return nil, &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Failed to store EPUB in cache."}
	}
	return contentFlightResult{committed: true, sizeBytes: res.SizeBytes}, nil
}

func (s *Server) handleContentFlightCompletion(w http.ResponseWriter, r *http.Request, subDir, finalKey string, allowedHosts map[string]struct{}, val any, err error) {
	if err != nil {
		var fail *httpFailure
		if errors.As(err, &fail) {
			writeFailureError(w, r, fail)
			return
		}
		writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Upstream EPUB request failed.")
		return
	}
	flightRes, ok := val.(contentFlightResult)
	if !ok {
		writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Unexpected internal EPUB result.")
		return
	}
	if flightRes.committed && s.serveCachedEPUB(w, r, subDir, finalKey, allowedHosts) {
		return
	}
	if flightRes.passthrough {
		f, err := s.cache.OpenReadOnlyTempEPUB(subDir, flightRes.tmpName)
		if err == nil {
			defer f.Close() //nolint:errcheck // closing read-only passthrough FD
			streamEPUBFile(w, r, f, flightRes.sizeBytes)
			return
		}
	}
	writeJSONError(w, r, http.StatusBadGateway, "upstream_error", "Cached EPUB became unavailable.")
}

func (s *Server) fetchGutenbergWithFallback(sfCtx, reqCtx context.Context, workRef, bookID string, dst *os.File) (upstream.EPUBFetchResult, error) {
	allowed := map[string]struct{}{"www.gutenberg.org": {}}
	primaryURL := fmt.Sprintf("https://www.gutenberg.org/ebooks/%s.epub.noimages", bookID)
	fallbackURL := fmt.Sprintf("https://www.gutenberg.org/ebooks/%s.epub3.images", bookID)

	var res upstream.EPUBFetchResult
	err := s.runWithUpstreamGate(
		sfCtx, primaryURL,
		s.contentSem, s.contentGlobalLimiter,
		"content_global", "content_concurrency", "/v1/content", "Upstream EPUB rate limit exceeded.",
		func() (bool, error) {
			return s.fetchGutenbergPrimaryOrFallback(sfCtx, reqCtx, workRef, primaryURL, fallbackURL, allowed, dst, &res)
		},
	)
	return res, err
}

func (s *Server) fetchGutenbergPrimaryOrFallback(
	sfCtx, reqCtx context.Context,
	workRef, primaryURL, fallbackURL string,
	allowed map[string]struct{},
	dst *os.File,
	out *upstream.EPUBFetchResult,
) (bool, error) {
	res, err := s.upstream.FetchEPUBToFile(sfCtx, primaryURL, allowed, dst)
	if err == nil {
		*out = res
		return true, nil
	}
	if !errors.Is(err, upstream.ErrUpstreamNotFound) {
		return false, s.classifyAndMaybeNegCacheGutenberg(reqCtx, primaryURL, workRef, err)
	}
	if s.contentGlobalLimiter != nil {
		if ok, retry, reason := s.contentGlobalLimiter.AllowWithReason(); !ok {
			s.logger.WarnThrottled("upstream_rate_limited", "content_global", "Upstream EPUB rate limit exceeded.", obs.DefaultCooldown,
				"limiter", "content_global",
				"limit_kind", reason,
				"retry_after_sec", retry,
				"route", "/v1/content",
			)
			return false, &httpFailure{status: http.StatusTooManyRequests, code: "rate_limited", message: "Upstream EPUB rate limit exceeded.", retryAfter: retry}
		}
	}
	res, fallbackErr := s.upstream.FetchEPUBToFile(sfCtx, fallbackURL, allowed, dst)
	if fallbackErr == nil {
		*out = res
		return true, nil
	}
	return errors.Is(fallbackErr, upstream.ErrUpstreamNotFound), s.classifyAndMaybeNegCacheGutenberg(reqCtx, fallbackURL, workRef, fallbackErr)
}

func (s *Server) classifyAndMaybeNegCacheGutenberg(reqCtx context.Context, targetURL, workRef string, err error) *httpFailure {
	if errors.Is(err, upstream.ErrUpstreamNotFound) {
		s.negativeCache.Put(workRef, http.StatusNotFound, "not_found", "Requested Gutenberg EPUB was not found.")
		return &httpFailure{status: http.StatusNotFound, code: "not_found", message: "Requested Gutenberg EPUB was not found."}
	}
	if errors.Is(err, upstream.ErrEPUBTooLarge) || errors.Is(err, upstream.ErrInvalidEPUBPayload) {
		s.negativeCache.Put(workRef, http.StatusBadGateway, "upstream_error", "Upstream EPUB failed size or format validation.")
		return &httpFailure{status: http.StatusBadGateway, code: "upstream_error", message: "Upstream EPUB failed size or format validation."}
	}
	return s.mapUpstreamErrorWithObs(reqCtx, targetURL, "/v1/content", err)
}

func writeStaticEPUBBytes(w http.ResponseWriter, r *http.Request, body []byte) {
	setWriteDeadline(w, streamChunkDeadline)
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body) //nolint:errcheck // network response write
}

func streamEPUBFile(w http.ResponseWriter, r *http.Request, f *os.File, sizeBytes int64) {
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Length", strconv.FormatInt(sizeBytes, 10))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}

	buf := make([]byte, streamCopyChunkBytes)
	for {
		setWriteDeadline(w, streamChunkDeadline)
		n, readErr := f.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}
