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
	"github.com/arnavsx3/luthen/internal/identity"
)

func main() {
	logger := api.NewLogger("identity")
	if err := run(logger); err != nil {
		logger.Error("service stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	dsn, err := config.Require("DATABASE_URL")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()

	mux := api.NewMux(logger, "identity",
		api.DatabaseCheck("identity", pool, "tombstones"),
	)
	identity.NewService(pool, logger).Register(mux)
	return api.Run(ctx, logger, config.ListenAddr("8081"), mux)
}
