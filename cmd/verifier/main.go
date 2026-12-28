package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
	"github.com/arnavsx3/luthen/internal/evidence"
	"github.com/arnavsx3/luthen/internal/verifier"
)

func main() {
	logger := api.NewLogger("verifier")
	if err := run(logger); err != nil {
		logger.Error("service stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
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
	manifestPath := config.Env("POLICY_MANIFEST_PATH", "/config/policy-manifest.json")
	manifest, err := evidence.LoadManifestFile(manifestPath)
	if err != nil {
		return fmt.Errorf("load policy manifest: %w", err)
	}
	signingKeyPath, err := config.Require("VERIFIER_SIGNING_KEY_PATH")
	if err != nil {
		return err
	}
	signingKey, err := evidence.LoadSigningKey(signingKeyPath)
	if err != nil {
		return fmt.Errorf("load verifier signing key: %w", err)
	}
	keyID, err := config.Require("VERIFIER_KEY_ID")
	if err != nil {
		return err
	}
	pepperRaw, err := config.Require("VERIFIER_SUBJECT_PEPPER_B64")
	if err != nil {
		return err
	}
	pepper, err := evidence.ParsePepperB64(pepperRaw)
	if err != nil {
		return fmt.Errorf("invalid VERIFIER_SUBJECT_PEPPER_B64: %w", err)
	}
	wait, err := parsePositiveDuration("VERIFY_WAIT", 5*time.Second)
	if err != nil {
		return err
	}

	svc, err := verifier.NewService(verifier.Config{
		ProfileURL: profileURL,
		OrdersURL:  ordersURL,
		SearchURL:  searchURL,
		KeysURL:    keysURL,
		Manifest:   manifest,
		SigningKey: signingKey,
		KeyID:      keyID,
		Pepper:     pepper,
		Wait:       wait,
	}, logger)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := api.NewMux(logger, "verifier",
		manifestReadyCheck(manifestPath, manifest.Hash),
	)
	svc.Register(mux)
	logger.Info("verifier configured", "key_id", keyID, "policy_manifest_hash", manifest.Hash)
	return api.Run(ctx, logger, config.ListenAddr("8086"), mux)
}

func manifestReadyCheck(path, expectedHash string) api.ReadyCheck {
	return api.ReadyCheck{
		Name: "manifest",
		Check: func(context.Context) error {
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read policy manifest: %w", err)
			}
			if got := evidence.ManifestHash(data); got != expectedHash {
				return fmt.Errorf("policy manifest changed after startup")
			}
			return nil
		},
	}
}

func parsePositiveDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := config.Env(key, fallback.String())
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", key, raw)
	}
	return value, nil
}
