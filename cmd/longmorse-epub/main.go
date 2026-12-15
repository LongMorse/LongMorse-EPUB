// Command longmorse-epub runs the LongMorse EPUB source plugin server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
	"github.com/LongMorse/LongMorse-EPUB/internal/server"
	samplesembed "github.com/LongMorse/LongMorse-EPUB/samples"
	"github.com/LongMorse/LongMorse-EPUB/web"
)

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	sampleEntries, err := samples.Load(samplesembed.FS)
	if err != nil {
		return fmt.Errorf("load embedded samples: %w", err)
	}

	handler, err := server.New(sampleEntries, web.WorkerJS)
	if err != nil {
		return fmt.Errorf("init HTTP server: %w", err)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("longmorse-epub listening on %s (%d embedded samples)", cfg.ListenAddr, len(sampleEntries))
		if listenErr := srv.ListenAndServe(); listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			errCh <- listenErr
		}
		close(errCh)
	}()

	select {
	case listenErr := <-errCh:
		return listenErr
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "longmorse-epub: %v\n", err)
		os.Exit(1)
	}
}
