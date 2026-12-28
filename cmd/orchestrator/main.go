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
	"github.com/arnavsx3/luthen/internal/orchestrator"
)

func main() {
	logger := api.NewLogger("orchestrator")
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
	identityURL, err := config.Require("IDENTITY_URL")
	if err != nil {
		return err
	}
	profileURL, err := config.Require("PROFILE_URL")
	if err != nil {
		return err
	}
	ordersURL, err := config.Require("ORDERS_URL")
	if err != nil {
		return err
	}
	searchURL, err := config.Require("SEARCH_URL")
	if err != nil {
		return err
	}
	keysURL, err := config.Require("KEYS_URL")
	if err != nil {
		return err
	}
	verifierURL, err := config.Require("VERIFIER_URL")
	if err != nil {
		return err
	}

	maxAttempts, err := envPositiveInt("ORCH_MAX_ATTEMPTS", 5)
	if err != nil {
		return err
	}
	retryBase, err := envDuration("ORCH_RETRY_BASE", 200*time.Millisecond)
	if err != nil {
		return err
	}
	retryMax, err := envDuration("ORCH_RETRY_MAX", 5*time.Second)
	if err != nil {
		return err
	}
	leaseDuration, err := envDuration("ORCH_LEASE_DURATION", 30*time.Second)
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

	orch, err := orchestrator.New(pool, orchestrator.Config{
		IdentityURL:   identityURL,
		ProfileURL:    profileURL,
		OrdersURL:     ordersURL,
		SearchURL:     searchURL,
		KeysURL:       keysURL,
		VerifierURL:   verifierURL,
		MaxAttempts:   maxAttempts,
		RetryBase:     retryBase,
		RetryMax:      retryMax,
		LeaseDuration: leaseDuration,
	}, logger)
	if err != nil {
		return err
	}

	mux := api.NewMux(logger, "orchestrator",
		api.DatabaseCheck("orchestrator", pool, "deletion_requests"),
	)
	orch.Register(mux)

	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if err := orch.RunWorker(workerCtx); err != nil {
			logger.Error("orchestrator worker stopped", "error", err)
		}
	}()

	runErr := api.Run(ctx, logger, config.ListenAddr("8080"), mux)
	cancelWorker()
	<-workerDone
	return runErr
}

func envPositiveInt(key string, fallback int) (int, error) {
	raw := config.Env(key, strconv.Itoa(fallback))
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", key, raw)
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
