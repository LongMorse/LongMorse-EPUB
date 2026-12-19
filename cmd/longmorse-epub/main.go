// Command longmorse-epub runs the LongMorse EPUB source plugin server.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
	"github.com/LongMorse/LongMorse-EPUB/internal/server"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
	samplesembed "github.com/LongMorse/LongMorse-EPUB/samples"
	"github.com/LongMorse/LongMorse-EPUB/web"
)

const maintenanceInterval = 15 * time.Minute

func buildServerDependencies(bgCtx context.Context, cfg config.Config, sampleEntries []samples.Entry, logger *obs.Logger) (server.Dependencies, *cache.Cache, error) {
	deps := server.Dependencies{
		Samples:       sampleEntries,
		WorkerJS:      web.WorkerJS,
		Config:        cfg,
		Logger:        logger,
		BackgroundCtx: bgCtx,
	}
	if !cfg.EnableFeeds {
		return deps, nil, nil
	}

	diskCache, err := cache.New(cache.Options{
		RootDir:     cfg.CacheDir,
		MaxBytes:    cfg.CacheMaxBytes,
		InactiveTTL: cfg.CacheInactiveTTL,
	})
	if err != nil {
		return server.Dependencies{}, nil, fmt.Errorf("init disk cache: %w", err)
	}
	feedSem, err := limiter.NewSemaphore(cfg.FeedMaxConcurrency)
	if err != nil {
		_ = diskCache.Close() //nolint:errcheck // closing cache on init error
		return server.Dependencies{}, nil, fmt.Errorf("init feed semaphore: %w", err)
	}
	contentSem, err := limiter.NewSemaphore(cfg.ContentMaxConcurrency)
	if err != nil {
		_ = diskCache.Close() //nolint:errcheck // closing cache on init error
		return server.Dependencies{}, nil, fmt.Errorf("init content semaphore: %w", err)
	}

	deps.Cache = diskCache
	deps.UserLimiter = limiter.NewUserLimiter(cfg.UserRatePerMin, cfg.UserRateBurst, nil)
	deps.AnonLimiter = limiter.NewGlobalLimiter(cfg.AnonRatePerMin, cfg.AnonRateBurst, cfg.AnonMaxHour, nil)
	deps.FeedGlobalLimiter = limiter.NewGlobalLimiter(cfg.FeedGlobalRatePerMin, cfg.FeedGlobalRateBurst, cfg.FeedGlobalMaxHour, nil)
	deps.ContentGlobalLimiter = limiter.NewGlobalLimiter(cfg.ContentGlobalRatePerMin, cfg.ContentGlobalRateBurst, cfg.ContentGlobalMaxHour, nil)
	deps.FeedSem = feedSem
	deps.ContentSem = contentSem
	deps.Upstream = upstream.NewClient(upstream.Options{
		UserAgent: fmt.Sprintf("LongMorse-EPUB/%s (+https://github.com/LongMorse/LongMorse-EPUB)", server.PluginVersion),
	})
	return deps, diskCache, nil
}

func run() error {
	logger := obs.NewLogger(os.Stdout)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if !cfg.EnableFeeds && cfg.FeedsFile != "" {
		logger.WarnThrottled(
			"config_warning",
			"EPUB_FEEDS_FILE",
			"EPUB_FEEDS_FILE is set while EPUB_ENABLE_FEEDS is false; remote feeds remain disabled",
			obs.DefaultCooldown,
		)
	}
	sampleEntries, err := samples.Load(samplesembed.FS)
	if err != nil {
		return fmt.Errorf("load embedded samples: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps, diskCache, err := buildServerDependencies(ctx, cfg, sampleEntries, logger)
	if err != nil {
		return err
	}
	if diskCache != nil {
		defer diskCache.Close() //nolint:errcheck // shutdown cleanup
		go runMaintenanceLoop(ctx, diskCache, logger)
	}

	handler, err := server.NewWithDependencies(deps)
	if err != nil {
		return fmt.Errorf("init HTTP server: %w", err)
	}
	handler.StartBootWarm()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      0, // Streaming deadlines are enforced per route via http.ResponseController.
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("longmorse-epub listening",
			"version", server.PluginVersion,
			"addr", cfg.ListenAddr,
			"samples", len(sampleEntries),
			"feeds_enabled", cfg.EnableFeeds,
		)
		if listenErr := srv.ListenAndServe(); listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			errCh <- listenErr
		}
		close(errCh)
	}()

	select {
	case listenErr := <-errCh:
		return listenErr
	case <-ctx.Done():
		stop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func runMaintenanceLoop(ctx context.Context, diskCache *cache.Cache, logger *obs.Logger) {
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := diskCache.SweepOrphanTempFiles(5 * time.Minute); err != nil {
				logger.Warn("orphan temp sweep error", "error", err.Error())
			}
			if err := diskCache.Prune(); err != nil {
				logger.Warn("cache prune error", "error", err.Error())
			}
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "longmorse-epub: %v\n", err)
		os.Exit(1)
	}
}
