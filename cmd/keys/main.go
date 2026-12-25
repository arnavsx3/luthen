package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
)

func main() {
	logger := api.NewLogger("keys")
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
	ledgerPath := config.Env("LEDGER_PATH", "/var/lib/luthen/ledger/revocations.log")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()

	mux := api.NewMux(logger, "keys",
		api.DatabaseCheck("keys", pool, "user_keys"),
		api.ReadyCheck{Name: "ledger", Check: ledgerReadableCheck(ledgerPath)},
	)
	return api.Run(ctx, logger, config.ListenAddr("8085"), mux)
}

// ledgerReadableCheck verifies the ledger volume is readable. The ledger file
// itself is created on first append, so an empty volume is ready.
func ledgerReadableCheck(path string) api.CheckFunc {
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := filepath.Dir(path)
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("ledger directory %s: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("ledger directory path %s is not a directory", dir)
		}
		dirHandle, err := os.Open(dir)
		if err != nil {
			return fmt.Errorf("open ledger directory: %w", err)
		}
		_ = dirHandle.Close()

		fileInfo, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat ledger file: %w", err)
		}
		if fileInfo.IsDir() {
			return fmt.Errorf("ledger path %s is a directory", path)
		}
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open ledger file: %w", err)
		}
		return file.Close()
	}
}
