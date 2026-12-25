package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

var (
	// ErrTombstoneNotFound means no tombstone exists for the user.
	ErrTombstoneNotFound = errors.New("tombstone not found")
	// ErrRequestIDConflict means the request_id is already used by another user.
	ErrRequestIDConflict = errors.New("request_id belongs to another user")
)

// Tombstone is Identity's durable record that a user was deleted.
type Tombstone struct {
	UserID       pgtype.UUID `json:"user_id"`
	Epoch        int64       `json:"epoch"`
	RequestID    pgtype.UUID `json:"request_id"`
	TombstonedAt time.Time   `json:"tombstoned_at"`
}

// Session is returned once on creation; only the token hash is stored.
type Session struct {
	SessionID pgtype.UUID `json:"session_id"`
	Token     string      `json:"token"`
}

// Service owns Identity's database operations.
type Service struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
}

func NewService(pool *pgxpool.Pool, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{pool: pool, logger: logger}
}

func (s *Service) begin(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// Tombstone installs Identity's fence, records one tombstone per user, and
// revokes all active sessions in one transaction. Replays return the existing
// tombstone; reusing a request_id owned by another user is a conflict.
func (s *Service) Tombstone(ctx context.Context, userID, requestID pgtype.UUID) (Tombstone, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Tombstone{}, fmt.Errorf("begin tombstone tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: serializes tombstone retries before touching data rows.
	if err := fence.Install(ctx, tx, userID, 1); err != nil {
		return Tombstone{}, fmt.Errorf("install identity fence: %w", err)
	}

	var row Tombstone
	err = tx.QueryRow(ctx, `
		INSERT INTO tombstones (request_id, user_id, epoch)
		VALUES ($1, $2, 1)
		ON CONFLICT DO NOTHING
		RETURNING request_id, user_id, epoch, tombstoned_at
	`, requestID, userID).Scan(&row.RequestID, &row.UserID, &row.Epoch, &row.TombstonedAt)
	switch {
	case err == nil:
		row.TombstonedAt = row.TombstonedAt.UTC()
	case errors.Is(err, pgx.ErrNoRows):
		if err := resolveTombstoneConflict(ctx, tx, userID, requestID, &row); err != nil {
			return Tombstone{}, err
		}
	default:
		return Tombstone{}, fmt.Errorf("insert tombstone: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sessions
		SET revoked_at = now()
		WHERE user_id = $1 AND revoked_at IS NULL
	`, userID); err != nil {
		return Tombstone{}, fmt.Errorf("revoke sessions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Tombstone{}, fmt.Errorf("commit tombstone: %w", err)
	}
	return row, nil
}

func resolveTombstoneConflict(ctx context.Context, tx pgx.Tx, userID, requestID pgtype.UUID, row *Tombstone) error {
	var owner pgtype.UUID
	err := tx.QueryRow(ctx, `
		SELECT user_id FROM tombstones WHERE request_id = $1
	`, requestID).Scan(&owner)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("lookup tombstone by request_id: %w", err)
	}
	if err == nil && owner != userID {
		return ErrRequestIDConflict
	}

	err = tx.QueryRow(ctx, `
		SELECT request_id, user_id, epoch, tombstoned_at
		FROM tombstones
		WHERE user_id = $1
	`, userID).Scan(&row.RequestID, &row.UserID, &row.Epoch, &row.TombstonedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("tombstone insert conflicted without an existing row")
	}
	if err != nil {
		return fmt.Errorf("lookup tombstone by user: %w", err)
	}
	row.TombstonedAt = row.TombstonedAt.UTC()
	return nil
}

// GetTombstone reads the user's tombstone, if any.
func (s *Service) GetTombstone(ctx context.Context, userID pgtype.UUID) (Tombstone, error) {
	var row Tombstone
	err := s.pool.QueryRow(ctx, `
		SELECT request_id, user_id, epoch, tombstoned_at
		FROM tombstones
		WHERE user_id = $1
	`, userID).Scan(&row.RequestID, &row.UserID, &row.Epoch, &row.TombstonedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tombstone{}, ErrTombstoneNotFound
	}
	if err != nil {
		return Tombstone{}, fmt.Errorf("get tombstone: %w", err)
	}
	row.TombstonedAt = row.TombstonedAt.UTC()
	return row, nil
}

// CreateSession runs the fence write protocol and stores only the token hash.
func (s *Service) CreateSession(ctx context.Context, userID pgtype.UUID) (Session, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Session{}, fmt.Errorf("begin session tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first, same transaction as the session insert.
	if _, _, err := fence.AcquireForWrite(ctx, tx, userID); err != nil {
		return Session{}, err
	}

	sessionID, err := api.NewUUID()
	if err != nil {
		return Session{}, err
	}
	token, err := newSessionToken()
	if err != nil {
		return Session{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, user_id, token_hash)
		VALUES ($1, $2, $3)
	`, sessionID, userID, hashToken(token)); err != nil {
		return Session{}, fmt.Errorf("insert session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Session{}, fmt.Errorf("commit session: %w", err)
	}
	return Session{SessionID: sessionID, Token: token}, nil
}

func newSessionToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
