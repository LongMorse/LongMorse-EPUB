package server

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/opds2"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const maxBootWarmAttempts = 3

var errBootNoRetry = errors.New("non-retryable boot warm error")

func defaultBootBackoff(attempt int) time.Duration {
	base := 5 * time.Second
	if attempt > 0 {
		base = 25 * time.Second
	}
	jitter := 0.8 + rand.Float64()*0.4 // +/- 20%
	return time.Duration(float64(base) * jitter)
}

// StartBootWarm launches asynchronous sequential warming of configured OPDS 2.0 root catalogs.
func (s *Server) StartBootWarm() {
	s.bootWarmOnce.Do(func() {
		if !s.cfg.EnableFeeds {
			s.bootWarmDone.Store(true)
			return
		}
		opds2Feeds := collectOPDS2Feeds(s.cfg.Feeds)
		if len(opds2Feeds) == 0 {
			s.bootWarmDone.Store(true)
			return
		}
		go s.runBootWarmLoop(opds2Feeds)
	})
}

func collectOPDS2Feeds(feedsCfg []config.FeedConfig) []config.FeedConfig {
	var out []config.FeedConfig
	for _, f := range feedsCfg {
		if f.Format == config.FormatOPDS2 {
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) runBootWarmLoop(opds2Feeds []config.FeedConfig) {
	defer s.bootWarmDone.Store(true)
	for _, f := range opds2Feeds {
		if s.bgCtx.Err() != nil {
			return
		}
		s.warmSingleOPDS2Root(f)
	}
}

func (s *Server) warmSingleOPDS2Root(feed config.FeedConfig) {
	var cached feeds.ParsedPage
	var meta cache.FeedMeta
	var fresh, hit bool
	if s.cache != nil {
		cached, meta, fresh, hit = s.cache.GetBrowse(feed.ID, "root", s.cfg.FeedFreshTTL)
		if hit && fresh {
			s.recordRootDescriptor(feed.ID, cached.Search)
			s.rehydrateNavTokens(feed.ID, cached.NavLinks)
			return
		}
	}

	if s.tryWarmRootWithRetries(feed, meta, hit) {
		return
	}
	if hit {
		s.recordRootDescriptor(feed.ID, cached.Search)
		s.rehydrateNavTokens(feed.ID, cached.NavLinks)
	}
}

func (s *Server) tryWarmRootWithRetries(feed config.FeedConfig, meta cache.FeedMeta, hasCached bool) bool {
	reqHost := hostFromURL(feed.FeedURL)
	for attempt := range maxBootWarmAttempts {
		if s.bgCtx.Err() != nil {
			return false
		}
		state, _, _, finishProbe := s.cooldown.Check(reqHost)
		if state == cooldownActive || state == cooldownProbeWait {
			return false
		}

		res := s.runBootWarmAttempt(feed, meta, hasCached, state == cooldownProbe, finishProbe)
		if res == bootAttemptOK {
			return true
		}
		if res == bootAttemptStop {
			return false
		}
		if attempt+1 < maxBootWarmAttempts && !sleepWithContext(s.bgCtx, s.bootBackoff(attempt)) {
			return false
		}
	}
	return false
}

type bootAttemptOutcome int

const (
	bootAttemptOK bootAttemptOutcome = iota
	bootAttemptRetry
	bootAttemptStop
)

func (s *Server) runBootWarmAttempt(
	feed config.FeedConfig,
	meta cache.FeedMeta,
	hasCached bool,
	isProbe bool,
	finishProbe func(bool),
) bootAttemptOutcome {
	val, err, _ := s.feedFlight.Do("browse:"+feed.ID+":root", func() (any, error) {
		ctx, cancel := context.WithTimeout(s.bgCtx, s.cfg.FeedUpstreamTimeout)
		defer cancel()
		return s.fetchOPDS2RootForWarm(ctx, feed, meta, hasCached)
	})
	if isProbe && finishProbe != nil {
		finishProbe(err == nil)
	}
	if err == nil {
		if okRes, ok := val.(sfPageResult); ok {
			s.recordRootDescriptor(feed.ID, okRes.page.Search)
			s.rehydrateNavTokens(feed.ID, okRes.page.NavLinks)
		}
		return bootAttemptOK
	}
	return classifyBootWarmError(err)
}

func classifyBootWarmError(err error) bootAttemptOutcome {
	if errors.Is(err, errBootNoRetry) {
		return bootAttemptStop
	}
	var fail *httpFailure
	if errors.As(err, &fail) {
		if fail.status == http.StatusTooManyRequests || fail.status == http.StatusServiceUnavailable {
			return bootAttemptStop
		}
	}
	return bootAttemptRetry
}

func (s *Server) fetchOPDS2RootForWarm(
	ctx context.Context,
	feed config.FeedConfig,
	prevMeta cache.FeedMeta,
	hasCached bool,
) (sfPageResult, error) {
	if s.upstream == nil || s.feedSem == nil {
		return sfPageResult{}, errBootNoRetry
	}
	if err := s.feedSem.Acquire(ctx); err != nil {
		s.logger.WarnThrottled("upstream_concurrency_timeout", "feed_concurrency", "Boot warm semaphore wait timed out", obs.DefaultCooldown,
			"limiter", "feed_concurrency",
			"route", "boot_warm",
		)
		return sfPageResult{}, err
	}
	defer s.feedSem.Release()

	cond := upstream.ConditionalHeaders{Accept: upstream.AcceptOPDS2}
	if hasCached {
		cond.ETag = prevMeta.ETag
		cond.LastModified = prevMeta.LastModified
	}
	res, err := s.upstream.FetchFeed(ctx, feed.FeedURL, feed.AllowedHostSet, cond)
	if err != nil {
		return sfPageResult{}, s.handleBootWarmUpstreamError(feed, err)
	}
	if res.NotModified && hasCached {
		if page, meta, ok := s.touchCachedFeed304(feed.ID, "root", res.ETag, res.LastModified); ok {
			return sfPageResult{page: page, fetchedAt: meta.FetchedAt}, nil
		}
	}
	return s.parseAndPersistOPDS2Root(feed, res)
}

func (s *Server) handleBootWarmUpstreamError(feed config.FeedConfig, err error) error {
	var be *upstream.BlockError
	if errors.As(err, &be) {
		s.logger.Alert("ssrf_blocked", be.TargetHost, "Boot warm upstream request blocked", obs.DefaultCooldown,
			"stage", string(be.Stage),
			"block_reason", string(be.Reason),
			"target_host", be.TargetHost,
			"blocked_ip_class", be.BlockedIPClass,
			"feed_id", feed.ID,
		)
		return errBootNoRetry
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) && ue.StatusCode > 0 {
		if ue.StatusCode == http.StatusTooManyRequests || ue.StatusCode == http.StatusServiceUnavailable {
			reqHost := hostFromURL(feed.FeedURL)
			finalHost := hostFromURL(ue.FinalURL)
			dur := s.cooldown.Record([]string{reqHost, finalHost}, ue.StatusCode, ue.RetryAfter)
			s.logger.WarnThrottled("upstream_throttled", reqHost, "Upstream host throttled during boot warm", obs.DefaultCooldown,
				"host", reqHost,
				"status_code", ue.StatusCode,
				"cooldown_sec", int(dur.Seconds()),
				"route", "boot_warm",
			)
			return cooldownFailure(ue.StatusCode, int(dur.Seconds()))
		}
		if ue.StatusCode >= 400 && ue.StatusCode < 500 {
			return errBootNoRetry
		}
	}
	return err
}

func (s *Server) parseAndPersistOPDS2Root(feed config.FeedConfig, res upstream.FeedFetchResult) (sfPageResult, error) {
	finalURL := res.FinalURL
	if finalURL == "" {
		finalURL = feed.FeedURL
	}
	parsed, droppedHosts, err := feeds.ParseOPDS2Page(feed.ID, finalURL, "root", res.Body, feed.AllowedHostSet)
	if err != nil {
		if errors.Is(err, opds2.ErrInvalidFeed) {
			return sfPageResult{}, errBootNoRetry
		}
		return sfPageResult{}, err
	}
	s.logDroppedHosts(context.Background(), feed.ID, droppedHosts)
	if s.cache == nil {
		return sfPageResult{page: parsed, fetchedAt: s.now().UTC()}, nil
	}
	if err := s.cache.UpsertFeedItems(feed.ID, parsed.Items); err != nil {
		return sfPageResult{}, err
	}
	meta, err := s.cache.PutBrowse(feed.ID, "root", parsed, res.ETag, res.LastModified)
	if err != nil {
		return sfPageResult{}, err
	}
	return sfPageResult{page: parsed, fetchedAt: meta.FetchedAt}, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
