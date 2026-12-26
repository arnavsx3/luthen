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
	"github.com/arnavsx3/luthen/internal/keys"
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
	kek, err := loadKEK()
	if err != nil {
		return err
	}
	ledgerPath := config.Env("LEDGER_PATH", "/var/lib/luthen/ledger/revocations.log")
	ledger, err := keys.OpenLedger(ledgerPath)
	if err != nil {
		return fmt.Errorf("open revocation ledger: %w", err)
	}
	defer ledger.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()

	svc, err := keys.NewService(pool, ledger, kek, logger)
	if err != nil {
		return err
	}
	// Startup reconciliation removes any live rows for ledger-revoked users,
	// including rows resurrected by restoring an older key-DB backup.
	if err := svc.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile revoked keys: %w", err)
	}

	mux := api.NewMux(logger, "keys",
		api.DatabaseCheck("keys", pool, "user_keys"),
		api.ReadyCheck{Name: "ledger", Check: svc.CheckLedger},
	)
	svc.Register(mux)
	return api.Run(ctx, logger, config.ListenAddr("8085"), mux)
}

func loadKEK() ([]byte, error) {
	encoded, err := config.Require("LUTHEN_KEK_B64")
	if err != nil {
		return nil, err
	}
	kek, err := keys.ParseKEK(encoded)
	if err != nil {
		return nil, fmt.Errorf("invalid LUTHEN_KEK_B64: %w", err)
	}
	return kek, nil
}
