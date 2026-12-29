//go:build integration || correctness

package testutil

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
)

// OpenPool connects to the database DSN in envVar, or skips the test when the
// variable is not configured.
func OpenPool(tb testing.TB, envVar, name string) *pgxpool.Pool {
	tb.Helper()
	dsn := os.Getenv(envVar)
	if dsn == "" {
		tb.Skipf("%s is not set; run make integration", envVar)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		tb.Fatalf("create %s pool: %v", name, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		tb.Fatalf("ping %s database: %v", name, err)
	}
	tb.Cleanup(pool.Close)
	return pool
}

// DiscardLogger returns a structured logger that drops output.
func DiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// MustUUID returns a fresh random UUID for a test user or resource.
func MustUUID(tb testing.TB) pgtype.UUID {
	tb.Helper()
	id, err := api.NewUUID()
	if err != nil {
		tb.Fatalf("generate test UUID: %v", err)
	}
	return id
}

// WaitForFenceLockWait waits until another session in the current database is
// blocked on a lock while executing a statement that touches user_fence.
func WaitForFenceLockWait(tb testing.TB, pool *pgxpool.Pool) {
	tb.Helper()
	WaitFor(tb, 5*time.Second, "fence operation to block on user_fence", func(ctx context.Context) (bool, error) {
		var waiting bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database()
				  AND state = 'active'
				  AND wait_event_type = 'Lock'
				  AND query ILIKE '%user_fence%'
			)
		`).Scan(&waiting)
		return waiting, err
	})
}
