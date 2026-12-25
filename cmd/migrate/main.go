package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
)

type database struct {
	name   string
	envVar string
}

var databases = []database{
	{name: "identity", envVar: "IDENTITY_DATABASE_URL"},
	{name: "profile", envVar: "PROFILE_DATABASE_URL"},
	{name: "orders", envVar: "ORDERS_DATABASE_URL"},
	{name: "search_source", envVar: "SEARCH_SOURCE_DSN"},
	{name: "search_index", envVar: "SEARCH_INDEX_DSN"},
	{name: "orchestrator", envVar: "ORCHESTRATOR_DATABASE_URL"},
	{name: "keys", envVar: "KEYS_DATABASE_URL"},
}

func main() {
	logger := api.NewLogger("migrate")
	if err := run(logger); err != nil {
		logger.Error("migration failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	root := config.Env("MIGRATIONS_DIR", "migrations")

	dsns := make(map[string]string, len(databases))
	for _, db := range databases {
		dsn, err := config.Require(db.envVar)
		if err != nil {
			return err
		}
		dsns[db.name] = dsn
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, db := range databases {
		dir := filepath.Join(root, db.name)
		if err := migrateDatabase(ctx, logger, db.name, dsns[db.name], dir); err != nil {
			return fmt.Errorf("migrate %s: %w", db.name, err)
		}
	}
	return nil
}

func migrateDatabase(ctx context.Context, logger *slog.Logger, name, dsn, dir string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() {
		_ = conn.Close(context.Background())
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    text PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read migrations directory %s: %w", dir, err)
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		versions = append(versions, entry.Name())
	}
	sort.Strings(versions)
	if len(versions) == 0 {
		return fmt.Errorf("no migration files found in %s", dir)
	}

	for _, version := range versions {
		var applied bool
		if err := conn.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)",
			version,
		).Scan(&applied); err != nil {
			return fmt.Errorf("check migration %s: %w", version, err)
		}
		if applied {
			logger.Info("migration already applied", "database", name, "version", version)
			continue
		}

		sqlBytes, err := os.ReadFile(filepath.Join(dir, version))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", version, err)
		}

		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes), pgx.QueryExecModeSimpleProtocol); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO schema_migrations (version) VALUES ($1)",
			version,
		); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", version, err)
		}
		logger.Info("migration applied", "database", name, "version", version)
	}
	return nil
}
