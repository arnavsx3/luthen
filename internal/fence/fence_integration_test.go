//go:build integration

package fence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/testutil"
)

func beginReadCommitted(t *testing.T, pool *pgxpool.Pool, ctx context.Context) pgx.Tx {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatalf("begin read committed tx: %v", err)
	}
	return tx
}

func TestFenceHelpersProtocolAndErrors(t *testing.T) {
	pool := testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)

	tx := beginReadCommitted(t, pool, ctx)
	var isolation string
	if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
		t.Fatalf("read transaction isolation: %v", err)
	}
	if isolation != "read committed" {
		t.Fatalf("transaction isolation = %q, want read committed", isolation)
	}
	status, epoch, err := AcquireForWrite(ctx, tx, userID)
	if err != nil {
		t.Fatalf("AcquireForWrite active user: %v", err)
	}
	if status != "active" || epoch != 0 {
		t.Fatalf("AcquireForWrite = (%q, %d), want (active, 0)", status, epoch)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit active fence: %v", err)
	}

	tx = beginReadCommitted(t, pool, ctx)
	if err := LockFencedForErase(ctx, tx, userID, 1); !errors.Is(err, ErrNotFenced) {
		t.Fatalf("LockFencedForErase active fence error = %v, want ErrNotFenced", err)
	}
	_ = tx.Rollback(ctx)

	tx = beginReadCommitted(t, pool, ctx)
	if err := Install(ctx, tx, userID, 0); err == nil {
		t.Fatal("Install epoch 0 returned nil error")
	}
	_ = tx.Rollback(ctx)

	tx = beginReadCommitted(t, pool, ctx)
	if err := Install(ctx, tx, userID, 1); err != nil {
		t.Fatalf("Install epoch 1: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit install epoch 1: %v", err)
	}

	tx = beginReadCommitted(t, pool, ctx)
	if _, _, err := AcquireForWrite(ctx, tx, userID); !errors.Is(err, ErrFenced) {
		t.Fatalf("post-fence AcquireForWrite error = %v, want ErrFenced", err)
	}
	_ = tx.Rollback(ctx)

	tx = beginReadCommitted(t, pool, ctx)
	if err := LockFencedForErase(ctx, tx, userID, 2); !errors.Is(err, ErrEpochMismatch) {
		t.Fatalf("LockFencedForErase wrong epoch error = %v, want ErrEpochMismatch", err)
	}
	_ = tx.Rollback(ctx)

	tx = beginReadCommitted(t, pool, ctx)
	if err := LockFencedForErase(ctx, tx, userID, 1); err != nil {
		t.Fatalf("LockFencedForErase matching epoch: %v", err)
	}
	_ = tx.Rollback(ctx)

	// Replaying the same epoch is a successful no-op.
	tx = beginReadCommitted(t, pool, ctx)
	if err := Install(ctx, tx, userID, 1); err != nil {
		t.Fatalf("replay Install epoch 1: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit replay epoch 1: %v", err)
	}

	tx = beginReadCommitted(t, pool, ctx)
	if err := Install(ctx, tx, userID, 2); err != nil {
		t.Fatalf("Install epoch 2: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit install epoch 2: %v", err)
	}
	tx = beginReadCommitted(t, pool, ctx)
	if err := Install(ctx, tx, userID, 1); err != nil {
		t.Fatalf("Install older epoch 1: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit older epoch 1: %v", err)
	}

	var statusAfter string
	var epochAfter int64
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&statusAfter, &epochAfter); err != nil {
		t.Fatalf("read final fence: %v", err)
	}
	if statusAfter != "fenced" || epochAfter != 2 {
		t.Fatalf("final fence = (%q, %d), want (fenced, 2)", statusAfter, epochAfter)
	}

	tx = beginReadCommitted(t, pool, ctx)
	if err := LockFencedForErase(ctx, tx, testutil.MustUUID(t), 1); !errors.Is(err, ErrNotFenced) {
		t.Fatalf("LockFencedForErase missing row error = %v, want ErrNotFenced", err)
	}
	_ = tx.Rollback(ctx)
}

func TestFenceInstallBlocksBehindPreFenceWrite(t *testing.T) {
	pool := testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)

	writeTx := beginReadCommitted(t, pool, ctx)
	defer writeTx.Rollback(ctx)
	if _, _, err := AcquireForWrite(ctx, writeTx, userID); err != nil {
		t.Fatalf("pre-fence AcquireForWrite: %v", err)
	}

	installDone := make(chan error, 1)
	go func() {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			installDone <- err
			return
		}
		defer tx.Rollback(ctx)
		if err := Install(ctx, tx, userID, 1); err != nil {
			installDone <- err
			return
		}
		installDone <- tx.Commit(ctx)
	}()

	testutil.WaitForFenceLockWait(t, pool)
	select {
	case err := <-installDone:
		t.Fatalf("fence install completed while pre-fence write held the share lock: %v", err)
	default:
	}

	if err := writeTx.Commit(ctx); err != nil {
		t.Fatalf("commit pre-fence write: %v", err)
	}
	select {
	case err := <-installDone:
		if err != nil {
			t.Fatalf("fence install after pre-fence write commit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fence install to finish")
	}

	tx := beginReadCommitted(t, pool, ctx)
	defer tx.Rollback(ctx)
	if _, _, err := AcquireForWrite(ctx, tx, userID); !errors.Is(err, ErrFenced) {
		t.Fatalf("post-fence AcquireForWrite error = %v, want ErrFenced", err)
	}
}
