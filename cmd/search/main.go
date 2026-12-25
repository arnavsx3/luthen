package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
	"github.com/arnavsx3/luthen/internal/search"
)

func main() {
	logger := api.NewLogger("search")
	if err := run(logger); err != nil {
		logger.Error("service stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	sourceDSN, err := config.Require("SEARCH_SOURCE_DSN")
	if err != nil {
		return err
	}
	indexDSN, err := config.Require("SEARCH_INDEX_DSN")
	if err != nil {
		return err
	}
	workerEnabled, err := envBool("WORKER_ENABLED", true)
	if err != nil {
		return err
	}
	pollInterval, err := envDuration("WORKER_POLL_INTERVAL", 200*time.Millisecond)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sourcePool, err := pgxpool.New(ctx, sourceDSN)
	if err != nil {
		return fmt.Errorf("create search source pool: %w", err)
	}
	defer sourcePool.Close()

	indexPool, err := pgxpool.New(ctx, indexDSN)
	if err != nil {
		return fmt.Errorf("create search index pool: %w", err)
	}
	defer indexPool.Close()

	svc := search.NewService(sourcePool, indexPool, logger)
	mux := api.NewMux(logger, "search",
		api.DatabaseCheck("search_source", sourcePool, "documents"),
		api.DatabaseCheck("search_index", indexPool, "documents"),
	)
	svc.Register(mux)

	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	workerDone := make(chan struct{})
	if workerEnabled {
		go func() {
			defer close(workerDone)
			if err := svc.RunWorker(workerCtx, pollInterval); err != nil {
				logger.Error("search worker stopped", "error", err)
			}
		}()
	} else {
		close(workerDone)
	}

	runErr := api.Run(ctx, logger, config.ListenAddr("8084"), mux)
	cancelWorker()
	<-workerDone
	return runErr
}

func envBool(key string, fallback bool) (bool, error) {
	raw := config.Env(key, strconv.FormatBool(fallback))
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean, got %q", key, raw)
	}
	return value, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := config.Env(key, fallback.String())
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", key, raw)
	}
	return value, nil
}
