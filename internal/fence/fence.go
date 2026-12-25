package fence

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	// ErrFenced means the user's fence is installed and writes must be rejected.
	ErrFenced = errors.New("user is fenced")
	// ErrNotFenced means an erase attempted to run without an installed fence.
	ErrNotFenced = errors.New("user is not fenced")
	// ErrEpochMismatch means the fence epoch does not match the erase request.
	ErrEpochMismatch = errors.New("fence epoch mismatch")
)

// MissingFenceRowError means the fence row could not be read. Callers must fail
// closed rather than treating this as an active user.
type MissingFenceRowError struct {
	UserID string
}

func (e *MissingFenceRowError) Error() string {
	return fmt.Sprintf("fence row for user %s is missing; failing closed", e.UserID)
}

// AcquireForWrite runs the fenced write protocol on tx: create an active fence
// row if absent, then lock and read it. The caller must begin tx at READ
// COMMITTED and must mutate data only in this same transaction.
//
// user_fence must be the first lock acquired in the transaction. Never call
// this on one connection and mutate on another.
func AcquireForWrite(ctx context.Context, tx pgx.Tx, userID pgtype.UUID) (status string, epoch int64, err error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_fence (user_id) VALUES ($1)
		ON CONFLICT (user_id) DO NOTHING
	`, userID); err != nil {
		return "", 0, fmt.Errorf("ensure fence row: %w", err)
	}

	err = tx.QueryRow(ctx, `
		SELECT status, epoch
		FROM user_fence
		WHERE user_id = $1
		FOR SHARE
	`, userID).Scan(&status, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, &MissingFenceRowError{UserID: userID.String()}
	}
	if err != nil {
		return "", 0, fmt.Errorf("lock fence row: %w", err)
	}
	if status == "fenced" {
		return status, epoch, ErrFenced
	}
	if status != "active" {
		return status, epoch, fmt.Errorf("unexpected fence status %q", status)
	}
	return status, epoch, nil
}

// Install upserts a fenced state at epoch. The epoch is monotonic: a replay at
// the same or an older epoch is a no-op and succeeds.
func Install(ctx context.Context, tx pgx.Tx, userID pgtype.UUID, epoch int64) error {
	if epoch <= 0 {
		return fmt.Errorf("fence epoch must be positive: %d", epoch)
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO user_fence (user_id, epoch, status, fenced_at)
		VALUES ($1, $2, 'fenced', now())
		ON CONFLICT (user_id) DO UPDATE
		SET status = 'fenced',
		    epoch = EXCLUDED.epoch,
		    fenced_at = COALESCE(user_fence.fenced_at, now())
		WHERE user_fence.epoch < EXCLUDED.epoch
		   OR (user_fence.epoch = EXCLUDED.epoch AND user_fence.status <> 'fenced')
	`, userID, epoch)
	if err != nil {
		return fmt.Errorf("install fence: %w", err)
	}
	if tag.RowsAffected() > 1 {
		return fmt.Errorf("install fence affected %d rows", tag.RowsAffected())
	}
	return nil
}

// LockFencedForErase locks the fence row first and requires it to already be
// fenced at the expected epoch. Missing, active, or wrong-epoch fences are
// rejected with typed conflicts.
func LockFencedForErase(ctx context.Context, tx pgx.Tx, userID pgtype.UUID, epoch int64) error {
	var status string
	var actualEpoch int64
	err := tx.QueryRow(ctx, `
		SELECT status, epoch
		FROM user_fence
		WHERE user_id = $1
		FOR UPDATE
	`, userID).Scan(&status, &actualEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFenced
	}
	if err != nil {
		return fmt.Errorf("lock fence row for erase: %w", err)
	}
	if status != "fenced" {
		return ErrNotFenced
	}
	if actualEpoch != epoch {
		return ErrEpochMismatch
	}
	return nil
}
