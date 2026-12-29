package profile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/fence"
)

// ErrProfileNotFound means the user has no profile row.
var ErrProfileNotFound = errors.New("profile not found")

// Profile is the stored user profile.
type Profile struct {
	UserID    pgtype.UUID `json:"user_id"`
	Email     string      `json:"email"`
	FullName  string      `json:"full_name"`
	Bio       *string     `json:"bio"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// ProfileInput carries fields written by the profile upsert.
type ProfileInput struct {
	Email    string
	FullName string
	Bio      *string
}

// hooks holds test-only callbacks. Production wiring leaves them nil.
type hooks struct {
	afterProfileWrite func(ctx context.Context, userID pgtype.UUID)
}

// Hooks exposes test-only deterministic callbacks. Production wiring leaves
// them nil; they are never exposed over HTTP.
type Hooks struct {
	AfterProfileWrite func(ctx context.Context, userID pgtype.UUID)
}

// Option customizes a Service at construction time.
type Option func(*Service)

// WithHooks installs test-only callbacks for deterministic barriers.
func WithHooks(h Hooks) Option {
	return func(s *Service) {
		s.hooks = hooks{afterProfileWrite: h.AfterProfileWrite}
	}
}

// Service owns Profile's database operations.
type Service struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	hooks  hooks
}

func NewService(pool *pgxpool.Pool, logger *slog.Logger, opts ...Option) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{pool: pool, logger: logger}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *Service) begin(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// UpsertProfile runs the fence write protocol before writing the profile row in
// the same READ COMMITTED transaction.
func (s *Service) UpsertProfile(ctx context.Context, userID pgtype.UUID, input ProfileInput) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin profile write tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: no data mutation before the fence is checked in this tx.
	if _, _, err := fence.AcquireForWrite(ctx, tx, userID); err != nil {
		return err
	}

	var bio any
	if input.Bio != nil {
		bio = *input.Bio
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO profiles (user_id, email, full_name, bio)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id) DO UPDATE
		SET email = EXCLUDED.email,
		    full_name = EXCLUDED.full_name,
		    bio = EXCLUDED.bio,
		    updated_at = now()
	`, userID, input.Email, input.FullName, bio); err != nil {
		return fmt.Errorf("upsert profile: %w", err)
	}
	if s.hooks.afterProfileWrite != nil {
		s.hooks.afterProfileWrite(ctx, userID)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit profile write: %w", err)
	}
	return nil
}

// GetProfile returns the profile row or ErrProfileNotFound.
func (s *Service) GetProfile(ctx context.Context, userID pgtype.UUID) (Profile, error) {
	var row Profile
	var bio pgtype.Text
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, email, full_name, bio, created_at, updated_at
		FROM profiles
		WHERE user_id = $1
	`, userID).Scan(&row.UserID, &row.Email, &row.FullName, &bio, &row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, ErrProfileNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("get profile: %w", err)
	}
	if bio.Valid {
		value := bio.String
		row.Bio = &value
	}
	row.CreatedAt = row.CreatedAt.UTC()
	row.UpdatedAt = row.UpdatedAt.UTC()
	return row, nil
}

// InstallFence applies the monotonic fence upsert and returns the resulting
// epoch.
func (s *Service) InstallFence(ctx context.Context, userID pgtype.UUID, epoch int64) (int64, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin fence install tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := fence.Install(ctx, tx, userID, epoch); err != nil {
		return 0, err
	}
	var actual int64
	if err := tx.QueryRow(ctx, `
		SELECT epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&actual); err != nil {
		return 0, fmt.Errorf("read installed fence epoch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit fence install: %w", err)
	}
	return actual, nil
}

// Erase locks the fenced row first, hard-deletes the profile, and reports the
// affected row count. Retries are no-ops returning zero deleted rows.
func (s *Service) Erase(ctx context.Context, userID pgtype.UUID, epoch int64) (deletedRows int64, residualPII int64, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("begin erase tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: erase must never lock or mutate data before this check.
	if err := fence.LockFencedForErase(ctx, tx, userID, epoch); err != nil {
		return 0, 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM profiles WHERE user_id = $1`, userID)
	if err != nil {
		return 0, 0, fmt.Errorf("delete profile: %w", err)
	}
	deletedRows = tag.RowsAffected()
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, userID).Scan(&residualPII); err != nil {
		return 0, 0, fmt.Errorf("count residual profiles: %w", err)
	}
	if residualPII != 0 {
		return 0, 0, fmt.Errorf("profile erase left %d rows", residualPII)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("commit erase: %w", err)
	}
	return deletedRows, residualPII, nil
}

// Attestation counts profile rows still present for the user.
func (s *Service) Attestation(ctx context.Context, userID pgtype.UUID) (int64, error) {
	var count int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, userID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count profiles: %w", err)
	}
	return count, nil
}
