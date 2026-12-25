package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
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

	mux := api.NewMux(logger, "search",
		api.DatabaseCheck("search_source", sourcePool, "documents"),
		api.DatabaseCheck("search_index", indexPool, "documents"),
	)
	return api.Run(ctx, logger, config.ListenAddr("8084"), mux)
}
